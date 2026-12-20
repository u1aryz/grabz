package hls

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

type countTrack struct{ bytes, segs atomic.Int64 }

func (c *countTrack) AddBytes(n int64) { c.bytes.Add(n) }
func (c *countTrack) SegmentDone()     { c.segs.Add(1) }
func (c *countTrack) Finish()          {}

var _ progress.Track = (*countTrack)(nil)

func testClient() *httpx.Client {
	return httpx.New(httpx.Config{Retries: 0, Timeout: 5 * time.Second})
}

func segData(i, size int) []byte { return bytes.Repeat([]byte{byte('a' + i%26)}, size) }

func TestDownloadWritesInOrderWithinLimit(t *testing.T) {
	const n, size, limit = 24, 1000, 4
	var inflight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		i, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/s"), ".ts"))
		time.Sleep(time.Duration(rand.IntN(30)) * time.Millisecond)
		_, _ = w.Write(segData(i, size))
	}))
	defer srv.Close()

	m := &Media{}
	var want []byte
	for i := range n {
		m.Segments = append(m.Segments, Segment{URL: fmt.Sprintf("%s/s%d.ts", srv.URL, i), Seq: uint64(i)})
		want = append(want, segData(i, size)...)
	}
	var out bytes.Buffer
	tr := &countTrack{}
	if err := Download(t.Context(), testClient(), m, &out, DownloadOptions{Limiter: NewLimiter(limit), Track: tr}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatal("output is not the segments in playlist order")
	}
	if p := peak.Load(); p > limit || p < 2 {
		t.Errorf("peak in-flight requests = %d, want 2..%d", p, limit)
	}
	if tr.segs.Load() != n || tr.bytes.Load() != n*size {
		t.Errorf("progress: segs=%d bytes=%d", tr.segs.Load(), tr.bytes.Load())
	}
}

func TestDownloadSharedLimiterBoundsTwoTracks(t *testing.T) {
	var inflight, peak atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		cur := inflight.Add(1)
		defer inflight.Add(-1)
		for {
			p := peak.Load()
			if cur <= p || peak.CompareAndSwap(p, cur) {
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()
	track := func() *Media {
		m := &Media{}
		for i := range 12 {
			m.Segments = append(m.Segments, Segment{URL: fmt.Sprintf("%s/%d", srv.URL, i)})
		}
		return m
	}
	lim := NewLimiter(3)
	errs := make(chan error, 2)
	for range 2 {
		go func() {
			errs <- Download(t.Context(), testClient(), track(), &bytes.Buffer{}, DownloadOptions{Limiter: lim, Track: &countTrack{}})
		}()
	}
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if p := peak.Load(); p > 3 {
		t.Errorf("peak in-flight across tracks = %d, want <= 3", p)
	}
}

func TestDownloadFailureStops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/bad" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	defer srv.Close()
	lim := NewLimiter(2)
	m := &Media{Segments: []Segment{{URL: srv.URL + "/a"}, {URL: srv.URL + "/bad"}, {URL: srv.URL + "/c"}}}
	err := Download(context.Background(), testClient(), m, &bytes.Buffer{}, DownloadOptions{Limiter: lim, Track: &countTrack{}})
	var he *httpx.Error
	if err == nil || !errors.As(err, &he) || he.Status != 403 {
		t.Fatalf("err = %v", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	for i := range lim.Size() {
		if err := lim.Acquire(ctx); err != nil {
			t.Fatalf("limiter slot %d leaked after Download error: %v", i, err)
		}
	}
	for range lim.Size() {
		lim.Release()
	}
}

func encrypt(t *testing.T, plain, key []byte, iv [16]byte) []byte {
	t.Helper()
	pad := aes.BlockSize - len(plain)%aes.BlockSize
	data := append(bytes.Clone(plain), bytes.Repeat([]byte{byte(pad)}, pad)...)
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(data, data)
	return data
}

func TestDecryptRoundTripAndErrors(t *testing.T) {
	key := bytes.Repeat([]byte{7}, 16)
	iv := [16]byte{1}
	plain := []byte("hello transport stream")
	got, err := decrypt(encrypt(t, plain, key, iv), key, iv)
	if err != nil || !bytes.Equal(got, plain) {
		t.Fatalf("got %q, %v", got, err)
	}
	if _, err := decrypt([]byte("short"), key, iv); err == nil {
		t.Error("non-block-multiple must fail")
	}
	if _, err := decrypt(encrypt(t, plain, key, iv), bytes.Repeat([]byte{8}, 16), iv); err == nil {
		t.Error("wrong key must fail on padding")
	}
	block, _ := aes.NewCipher(key)
	badPad := append([]byte("0123456789abc"), 1, 2, 3)
	cipher.NewCBCEncrypter(block, iv[:]).CryptBlocks(badPad, badPad)
	if _, err := decrypt(badPad, key, iv); err == nil {
		t.Error("padding bytes that differ from the pad length must fail")
	}
}

func TestDownloadDecryptsDerivedIVAndFetchesKeyOnce(t *testing.T) {
	key := bytes.Repeat([]byte{9}, 16)
	var keyHits atomic.Int32
	k := &Key{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/key" {
			keyHits.Add(1)
			_, _ = w.Write(key)
			return
		}
		i, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/s"))
		_, _ = w.Write(encrypt(t, segData(i, 100), key, k.IVFor(uint64(100+i))))
	}))
	defer srv.Close()
	k.URL = srv.URL + "/key"
	m := &Media{}
	var want []byte
	for i := range 6 {
		m.Segments = append(m.Segments, Segment{URL: fmt.Sprintf("%s/s%d", srv.URL, i), Key: k, Seq: uint64(100 + i)})
		want = append(want, segData(i, 100)...)
	}
	var out bytes.Buffer
	if err := Download(t.Context(), testClient(), m, &out, DownloadOptions{Limiter: NewLimiter(3), Track: &countTrack{}}); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatal("decrypted output mismatch")
	}
	if keyHits.Load() != 1 {
		t.Errorf("key fetched %d times, want 1", keyHits.Load())
	}
}

func TestDownloadRejectsOversizedSegmentWithoutReadingItAll(t *testing.T) {
	prev := maxSegmentSize
	maxSegmentSize = 1024
	t.Cleanup(func() { maxSegmentSize = prev })

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chunk := make([]byte, 4096)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	m := &Media{Segments: []Segment{{URL: srv.URL + "/s"}}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := Download(ctx, testClient(), m, &bytes.Buffer{}, DownloadOptions{Limiter: NewLimiter(1), Track: &countTrack{}})
	if err == nil || !strings.Contains(err.Error(), "larger than 1024 bytes") {
		t.Fatalf("err=%v, want a segment size error before the deadline", err)
	}
}

func TestDownloadRetriesEmptyKeyResponse(t *testing.T) {
	key := bytes.Repeat([]byte{5}, 16)
	var keyHits atomic.Int32
	k := &Key{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/key" {
			if keyHits.Add(1) == 1 {
				return
			}
			_, _ = w.Write(key)
			return
		}
		_, _ = w.Write(encrypt(t, []byte("hello"), key, k.IVFor(0)))
	}))
	defer srv.Close()
	k.URL = srv.URL + "/key"
	c := httpx.New(httpx.Config{Retries: 1, Timeout: 5 * time.Second, Backoff: time.Millisecond})
	var out bytes.Buffer
	if err := Download(t.Context(), c, &Media{Segments: []Segment{{URL: srv.URL + "/s0", Key: k}}}, &out, DownloadOptions{Limiter: NewLimiter(1), Track: &countTrack{}}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "hello" || keyHits.Load() != 2 {
		t.Fatalf("out=%q keyHits=%d", out.String(), keyHits.Load())
	}
}

func TestKeyCacheEvictsOldestEntries(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		_, _ = w.Write(bytes.Repeat([]byte{1}, 16))
	}))
	defer srv.Close()

	kc := newKeyCache(testClient())
	kc.max = 2
	for _, p := range []string{"/k1", "/k2", "/k3", "/k2", "/k1"} {
		if _, err := kc.get(t.Context(), srv.URL+p); err != nil {
			t.Fatal(err)
		}
	}
	if hits["/k1"] != 2 || hits["/k2"] != 1 || hits["/k3"] != 1 {
		t.Fatalf("hits=%v, want k1 evicted (2) and k2/k3 cached (1)", hits)
	}
}

func TestDownloadRejectsOversizedKeyWithoutReadingItAll(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/key" {
			_, _ = w.Write(make([]byte, 16))
			return
		}
		chunk := make([]byte, 64<<10)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()
	m := &Media{Segments: []Segment{{URL: srv.URL + "/s", Key: &Key{URL: srv.URL + "/key"}}}}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := Download(ctx, testClient(), m, &bytes.Buffer{}, DownloadOptions{Limiter: NewLimiter(1), Track: &countTrack{}})
	if err == nil || !strings.Contains(err.Error(), "longer than 16 bytes") {
		t.Fatalf("err=%v, want a key size error before the deadline", err)
	}
}

func TestDownloadByteRangeAndInitOnce(t *testing.T) {
	file := make([]byte, 400)
	for i := range file {
		file[i] = byte(i)
	}
	var initHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/init" {
			initHits.Add(1)
			_, _ = w.Write([]byte("INIT"))
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
	}))
	defer srv.Close()
	init := &Init{URL: srv.URL + "/init"}
	m := &Media{Segments: []Segment{
		{URL: srv.URL + "/f", Range: &ByteRange{0, 100}, Init: init},
		{URL: srv.URL + "/f", Range: &ByteRange{100, 50}, Init: init},
	}}
	var out bytes.Buffer
	if err := Download(t.Context(), testClient(), m, &out, DownloadOptions{Limiter: NewLimiter(2), Track: &countTrack{}}); err != nil {
		t.Fatal(err)
	}
	want := append([]byte("INIT"), file[:150]...)
	if !bytes.Equal(out.Bytes(), want) || initHits.Load() != 1 {
		t.Fatalf("out len %d, init hits %d", out.Len(), initHits.Load())
	}
}

func TestDownloadByteRangeRetriedAfterMismatchedContentRange(t *testing.T) {
	file := []byte("0123456789")
	for name, cr := range map[string]string{"other range": "bytes 0-2/10", "missing": ""} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) == 1 {
					if cr != "" {
						w.Header().Set("Content-Range", cr)
					}
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write([]byte("xxx"))
					return
				}
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(file))
			}))
			defer srv.Close()
			m := &Media{Segments: []Segment{{URL: srv.URL + "/f", Range: &ByteRange{2, 3}}}}
			c := httpx.New(httpx.Config{Retries: 1, Timeout: 5 * time.Second, Backoff: time.Millisecond})
			var out bytes.Buffer
			tr := &countTrack{}
			if err := Download(t.Context(), c, m, &out, DownloadOptions{Limiter: NewLimiter(1), Track: tr}); err != nil {
				t.Fatal(err)
			}
			if out.String() != "234" || tr.bytes.Load() != 3 || calls.Load() != 2 {
				t.Fatalf("out=%q bytes=%d calls=%d", out.String(), tr.bytes.Load(), calls.Load())
			}
		})
	}
}

func TestDownloadRetriesEmptySegmentAndInit(t *testing.T) {
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		first := hits[r.URL.Path] == 1
		mu.Unlock()
		if !first {
			_, _ = io.WriteString(w, r.URL.Path)
		}
	}))
	defer srv.Close()
	m := &Media{Segments: []Segment{{URL: srv.URL + "/seg", Init: &Init{URL: srv.URL + "/init"}}}}
	c := httpx.New(httpx.Config{Retries: 1, Timeout: 5 * time.Second, Backoff: time.Millisecond})
	var out bytes.Buffer
	if err := Download(t.Context(), c, m, &out, DownloadOptions{Limiter: NewLimiter(1), Track: &countTrack{}}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "/init/seg" {
		t.Fatalf("out=%q, want the retried init and segment", out.String())
	}
}

func TestDownloadEmptySegmentFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer srv.Close()
	m := &Media{Segments: []Segment{{URL: srv.URL + "/seg"}}}
	err := Download(t.Context(), testClient(), m, &bytes.Buffer{}, DownloadOptions{Limiter: NewLimiter(1), Track: &countTrack{}})
	var he *httpx.Error
	if !errors.As(err, &he) {
		t.Fatalf("err=%v, want an *httpx.Error", err)
	}
}

func TestDownloadByteRangeFromServerIgnoringRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("0123456789"))
	}))
	defer srv.Close()
	m := &Media{Segments: []Segment{
		{URL: srv.URL + "/f", Range: &ByteRange{2, 3}},
		{URL: srv.URL + "/f", Range: &ByteRange{7, 3}},
	}}
	var out bytes.Buffer
	tr := &countTrack{}
	if err := Download(t.Context(), testClient(), m, &out, DownloadOptions{Limiter: NewLimiter(2), Track: tr}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "234789" || tr.bytes.Load() != 6 {
		t.Fatalf("out=%q, reported %d bytes, want 6", out.String(), tr.bytes.Load())
	}
}

func TestDownloadByteRangeWrongLengthBodyFails(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"200 short": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("0123")) },
		"206 short": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 2-4/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("23"))
		},
		"206 long": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Range", "bytes 2-4/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte("2345"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(h)
			defer srv.Close()
			m := &Media{Segments: []Segment{{URL: srv.URL + "/f", Range: &ByteRange{2, 3}}}}
			err := Download(t.Context(), testClient(), m, &bytes.Buffer{}, DownloadOptions{Limiter: NewLimiter(1), Track: &countTrack{}})
			var he *httpx.Error
			if !errors.As(err, &he) {
				t.Fatalf("err=%v, want an *httpx.Error", err)
			}
		})
	}
}

// bmp1x1 is a 58-byte 1x1 24-bit BMP, the image hosts most often put in front of a TS segment.
func bmp1x1() []byte {
	b := make([]byte, 58)
	copy(b, "BM")
	binary.LittleEndian.PutUint32(b[2:], 58)  // file size
	binary.LittleEndian.PutUint32(b[10:], 54) // pixel data offset
	binary.LittleEndian.PutUint32(b[14:], 40) // BITMAPINFOHEADER size
	binary.LittleEndian.PutUint32(b[18:], 1)  // width
	binary.LittleEndian.PutUint32(b[22:], 1)  // height
	binary.LittleEndian.PutUint16(b[26:], 1)  // planes
	binary.LittleEndian.PutUint16(b[28:], 24) // bits per pixel
	binary.LittleEndian.PutUint32(b[34:], 4)  // pixel data size
	copy(b[54:], []byte{0xff, 0xff, 0xff})    // one white pixel, padded to 4 bytes
	return b
}

// tinyImages returns a 1x1 image in each format hosts disguise TS segments as.
func tinyImages(t *testing.T) map[string][]byte {
	t.Helper()
	img := image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black, color.White})
	out := map[string][]byte{"bmp": bmp1x1()}
	for name, enc := range map[string]func(io.Writer, image.Image) error{
		"png":  png.Encode,
		"jpeg": func(w io.Writer, m image.Image) error { return jpeg.Encode(w, m, nil) },
		"gif":  func(w io.Writer, m image.Image) error { return gif.Encode(w, m, nil) },
	} {
		var b bytes.Buffer
		if err := enc(&b, img); err != nil {
			t.Fatal(err)
		}
		out[name] = b.Bytes()
	}
	return out
}

// bmp24 returns a w*h 24-bit uncompressed BMP whose pixel bytes are filled with fill.
func bmp24(w, h int, fill byte) []byte {
	stride := ((w*24 + 31) / 32) * 4
	pix := stride * h
	b := make([]byte, 54+pix)
	copy(b, "BM")
	binary.LittleEndian.PutUint32(b[2:], uint32(len(b)))
	binary.LittleEndian.PutUint32(b[10:], 54)
	binary.LittleEndian.PutUint32(b[14:], 40)
	binary.LittleEndian.PutUint32(b[18:], uint32(w))
	binary.LittleEndian.PutUint32(b[22:], uint32(h))
	binary.LittleEndian.PutUint16(b[26:], 1)
	binary.LittleEndian.PutUint16(b[28:], 24)
	binary.LittleEndian.PutUint32(b[34:], uint32(pix))
	for i := 54; i < len(b); i++ {
		b[i] = fill
	}
	return b
}

// fakeTS returns four MPEG-TS packets with a valid 4-byte header followed by fill.
func fakeTS(fill byte) []byte {
	var b []byte
	for range 4 {
		b = append(b, 0x47, 0x00, 0x00, 0x10)
		b = append(b, bytes.Repeat([]byte{fill}, tsPacketSize-4)...)
	}
	return b
}

// downloadBodies serves bodies as the segments of one playlist, AES-128 encrypted when key
// is set, and returns what Download writes.
func downloadBodies(t *testing.T, key []byte, bodies ...[]byte) []byte {
	t.Helper()
	k := &Key{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/key" {
			_, _ = w.Write(key)
			return
		}
		i, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/s"))
		b := bodies[i]
		if key != nil {
			b = encrypt(t, b, key, k.IVFor(uint64(i)))
		}
		_, _ = w.Write(b)
	}))
	defer srv.Close()
	k.URL = srv.URL + "/key"
	m := &Media{}
	for i := range bodies {
		seg := Segment{URL: fmt.Sprintf("%s/s%d", srv.URL, i), Seq: uint64(i)}
		if key != nil {
			seg.Key = k
		}
		m.Segments = append(m.Segments, seg)
	}
	var out bytes.Buffer
	if err := Download(t.Context(), testClient(), m, &out, DownloadOptions{Limiter: NewLimiter(2), Track: &countTrack{}}); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func TestDownloadDropsAnImageThatDisguisesATSSegment(t *testing.T) {
	images := tinyImages(t)
	bmpWithFalseTS := bmp24(32, 32, 0x01)
	for i := range 3 {
		copy(bmpWithFalseTS[100+i*tsPacketSize:], []byte{0x47, 0x00, 0x00, 0x10})
	}
	bmpTotalSize := func(ts []byte) []byte {
		b := slices.Concat(bmp24(32, 32, 0x02), ts)
		binary.LittleEndian.PutUint32(b[2:], uint32(len(b)))
		return b
	}
	want := slices.Concat(fakeTS(1), fakeTS(2))
	for _, tc := range []struct {
		name   string
		s0, s1 []byte
		key    []byte
	}{
		{"bmp", slices.Concat(images["bmp"], fakeTS(1)), slices.Concat(images["bmp"], fakeTS(2)), nil},
		{"png", slices.Concat(images["png"], fakeTS(1)), slices.Concat(images["png"], fakeTS(2)), nil},
		{"jpeg", slices.Concat(images["jpeg"], fakeTS(1)), slices.Concat(images["jpeg"], fakeTS(2)), nil},
		{"gif", slices.Concat(images["gif"], fakeTS(1)), slices.Concat(images["gif"], fakeTS(2)), nil},
		{"bmp aes-128", slices.Concat(images["bmp"], fakeTS(1)), slices.Concat(images["bmp"], fakeTS(2)), bytes.Repeat([]byte{3}, 16)},
		{"bmp with false sync inside", slices.Concat(bmpWithFalseTS, fakeTS(1)), slices.Concat(bmpWithFalseTS, fakeTS(2)), nil},
		{"bmp with total file size", bmpTotalSize(fakeTS(1)), bmpTotalSize(fakeTS(2)), nil},
		{"png with padding before ts", slices.Concat(images["png"], []byte{0, 0, 0, 0}, fakeTS(1)), slices.Concat(images["png"], []byte{0, 0, 0, 0}, fakeTS(2)), nil},
		{"truncated png signature", slices.Concat([]byte("\x89PNG\r\n\x1a\n"), fakeTS(1)), slices.Concat([]byte("\x89PNG\r\n\x1a\n"), fakeTS(2)), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := downloadBodies(t, tc.key, tc.s0, tc.s1)
			if !bytes.Equal(got, want) {
				t.Fatalf("got %d bytes starting % x, want the %d TS bytes", len(got), got[:min(8, len(got))], len(want))
			}
		})
	}
}

func TestDownloadKeepsSegmentsThatAreNotDisguisedTS(t *testing.T) {
	images := tinyImages(t)

	nonTSOneSyncNearTail := bytes.Repeat([]byte{0x01}, 1000)
	copy(nonTSOneSyncNearTail[len(nonTSOneSyncNearTail)-250:], []byte{0x47, 0x00, 0x00, 0x10})

	nonTSTwoSyncsNearTail := bytes.Repeat([]byte{0x01}, 1000)
	copy(nonTSTwoSyncsNearTail[len(nonTSTwoSyncsNearTail)-450:], []byte{0x47, 0x00, 0x00, 0x10})
	copy(nonTSTwoSyncsNearTail[len(nonTSTwoSyncsNearTail)-450+tsPacketSize:], []byte{0x47, 0x00, 0x00, 0x10})

	nonTSThreeSyncsThenGarbage := slices.Concat(
		images["png"],
		fakeTS(1)[:3*tsPacketSize],
		bytes.Repeat([]byte{0x02}, 500),
	)

	var largeJPEG bytes.Buffer
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x * 4), G: uint8(y * 4), B: uint8((x + y) * 2), A: 255})
		}
	}
	if err := jpeg.Encode(&largeJPEG, img, &jpeg.Options{Quality: 95}); err != nil {
		t.Fatal(err)
	}

	for name, body := range map[string][]byte{
		"plain TS":                          fakeTS(1),
		"image alone":                       bmp1x1(),
		"large 0x47-filled bmp alone":       bmp24(32, 32, 0x47),
		"large jpeg alone":                  largeJPEG.Bytes(),
		"image without a TS":                slices.Concat(bmp1x1(), bytes.Repeat([]byte{1}, 4*tsPacketSize)),
		"non-bmp starting with BM":          slices.Concat([]byte("BM\x00\x00\x00\x00\x01\x02\x03\x04"), fakeTS(1)),
		"image plus non-TS 1 sync near end": slices.Concat(bmp1x1(), nonTSOneSyncNearTail),
		"image plus non-TS 2 sync near end": slices.Concat(images["png"], nonTSTwoSyncsNearTail),
		"image plus 3 syncs then non-TS":    nonTSThreeSyncsThenGarbage,
	} {
		t.Run(name, func(t *testing.T) {
			if got := downloadBodies(t, nil, body); !bytes.Equal(got, body) {
				t.Errorf("got %d bytes starting % x, want the %d bytes unchanged", len(got), got[:min(8, len(got))], len(body))
			}
		})
	}
}

func TestDownloadKeepsFMP4SegmentsUnchanged(t *testing.T) {
	initData := []byte("ftyp-init")
	segData := slices.Concat(bmp1x1(), fakeTS(1))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/init" {
			_, _ = w.Write(initData)
			return
		}
		_, _ = w.Write(segData)
	}))
	defer srv.Close()
	init := &Init{URL: srv.URL + "/init"}
	m := &Media{
		Container: ContainerFMP4,
		Segments:  []Segment{{URL: srv.URL + "/s0", Init: init, Seq: 0}},
	}
	var out bytes.Buffer
	if err := Download(t.Context(), testClient(), m, &out, DownloadOptions{Limiter: NewLimiter(1), Track: &countTrack{}}); err != nil {
		t.Fatal(err)
	}
	want := slices.Concat(initData, segData)
	if !bytes.Equal(out.Bytes(), want) {
		t.Fatalf("got %d bytes, want %d bytes unchanged", out.Len(), len(want))
	}
}
