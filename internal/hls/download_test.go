package hls

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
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
	m := &Media{Segments: []Segment{{URL: srv.URL + "/a"}, {URL: srv.URL + "/bad"}, {URL: srv.URL + "/c"}}}
	err := Download(context.Background(), testClient(), m, &bytes.Buffer{}, DownloadOptions{Limiter: NewLimiter(2), Track: &countTrack{}})
	var he *httpx.Error
	if err == nil || !errors.As(err, &he) || he.Status != 403 {
		t.Fatalf("err = %v", err)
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
