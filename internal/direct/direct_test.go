package direct

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

type counter struct{ n atomic.Int64 }

func (c *counter) AddBytes(n int64) { c.n.Add(n) }
func (c *counter) SegmentDone()     {}
func (c *counter) Finish()          {}

func testData(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func client() *httpx.Client {
	return httpx.New(httpx.Config{Retries: 2, Timeout: 2 * time.Second, Backoff: time.Millisecond})
}

func tmpFile(t *testing.T) *os.File {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "out.part"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	return f
}

func TestProbeRanged(t *testing.T) {
	data := testData(1000)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	info, err := Probe(context.Background(), client(), srv.URL)
	if err != nil || !info.Ranged || info.Size != 1000 || len(info.Head) != 1 || info.Head[0] != data[0] || info.ContentType != "video/mp4" {
		t.Fatalf("info=%+v err=%v", info, err)
	}
}

func TestProbeWithoutRange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\nrest"))
	}))
	defer srv.Close()
	info, err := Probe(context.Background(), client(), srv.URL)
	if err != nil || info.Ranged || info.Size != 12 || !strings.HasPrefix(string(info.Head), "#EXTM3U") {
		t.Fatalf("info=%+v err=%v", info, err)
	}
}

func TestProbeUnknownLength(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("abc"))
	}))
	defer srv.Close()
	info, err := Probe(context.Background(), client(), srv.URL)
	if err != nil || info.Ranged || info.Size != progress.Unknown {
		t.Fatalf("info=%+v err=%v", info, err)
	}
}

func TestProbeFallsBackOnHTTP416(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			w.Header().Set("Content-Range", "bytes */0")
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Type", "video/mp4")
		w.Header().Set("Content-Length", "0")
	}))
	defer srv.Close()
	info, err := Probe(context.Background(), client(), srv.URL)
	if err != nil || info.Ranged || info.Size != 0 || info.ContentType != "video/mp4" {
		t.Fatalf("info=%+v err=%v", info, err)
	}
}

func TestProbeResetsStateAcrossRetries(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			conn, buf, _ := w.(http.Hijacker).Hijack()
			_, _ = fmt.Fprint(buf, "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes 0-0/1000\r\nContent-Length: 1\r\nETag: \"v1\"\r\n\r\n")
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		w.(http.Flusher).Flush()
		_, _ = w.Write([]byte("abc"))
	}))
	defer srv.Close()
	info, err := Probe(context.Background(), client(), srv.URL)
	if err != nil || info.Ranged || info.Size != progress.Unknown || info.Validator != "" || calls.Load() != 2 {
		t.Fatalf("info=%+v calls=%d err=%v", info, calls.Load(), err)
	}
}

func TestDownloadRangedMatchesAndUsesChunks(t *testing.T) {
	data := testData(1<<20 + 123)
	var ranges atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" {
			ranges.Add(1)
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	info, err := Probe(context.Background(), client(), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	f, c := tmpFile(t), &counter{}
	n, err := Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 4, ChunkSize: 100 << 10, Track: c})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) || n != int64(len(data)) {
		t.Fatalf("content mismatch, n=%d", n)
	}
	if c.n.Load() != int64(len(data)) {
		t.Fatalf("reported %d bytes, want %d", c.n.Load(), len(data))
	}
	if ranges.Load() < 11 {
		t.Fatalf("only %d range requests", ranges.Load())
	}
}

func TestDownloadStreamWhenNotRanged(t *testing.T) {
	data := testData(300 << 10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	info, err := Probe(context.Background(), client(), srv.URL)
	if err != nil || info.Ranged {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	f, c := tmpFile(t), &counter{}
	n, err := Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 4, Track: c})
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) || c.n.Load() != int64(len(data)) || n != int64(len(data)) {
		t.Fatalf("mismatch: len=%d reported=%d n=%d", len(got), c.n.Load(), n)
	}
}

func TestChunkRetriedAfterTruncatedBody(t *testing.T) {
	data := testData(10000)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=5000-9999" && calls.Add(1) == 1 {
			hj, _ := w.(http.Hijacker)
			conn, buf, _ := hj.Hijack()
			_, _ = fmt.Fprint(buf, "HTTP/1.1 206 Partial Content\r\nContent-Range: bytes 5000-9999/10000\r\nContent-Length: 5000\r\n\r\nshort")
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	f, c := tmpFile(t), &counter{}
	info := Info{Size: 10000, Ranged: true}
	if _, err := Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 2, ChunkSize: 5000, Track: c}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) || c.n.Load() != 10000 {
		t.Fatalf("mismatch: reported=%d", c.n.Load())
	}
}

func TestChunkRetriedAfterMismatchedContentRange(t *testing.T) {
	data := testData(10000)
	for name, cr := range map[string]string{
		"other range": "bytes 0-4999/10000",
		"other total": "bytes 5000-9999/20000",
		"missing":     "",
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Range") == "bytes=5000-9999" && calls.Add(1) == 1 {
					if cr != "" {
						w.Header().Set("Content-Range", cr)
					}
					w.WriteHeader(http.StatusPartialContent)
					_, _ = w.Write(bytes.Repeat([]byte{'x'}, 5000))
					return
				}
				http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
			}))
			defer srv.Close()
			f, c := tmpFile(t), &counter{}
			info := Info{Size: 10000, Ranged: true}
			if _, err := Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 2, ChunkSize: 5000, Track: c}); err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(f.Name())
			if !bytes.Equal(got, data) || c.n.Load() != 10000 || calls.Load() != 2 {
				t.Fatalf("file matches=%v reported=%d calls=%d", bytes.Equal(got, data), c.n.Load(), calls.Load())
			}
		})
	}
}

func TestRangedDownloadFailsWhenResourceChanges(t *testing.T) {
	v1, v2 := testData(10000), testData(10000)
	mod := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		etag1, etag2 string
		mod2         time.Time
		wantErr      bool
	}{
		{"strong etag", `"v1"`, `"v2"`, mod, true},
		{"last-modified", "", "", mod.Add(time.Hour), true},
		{"weak etag uses last-modified", `W/"v1"`, `W/"v2"`, mod.Add(time.Hour), true},
		{"unchanged", `"v1"`, `"v1"`, mod, false},
		{"unchanged with weak etag", `W/"v1"`, `W/"v1"`, mod, false},
		{"lowercase weak etag uses last-modified", `w/"v1"`, `w/"v2"`, mod.Add(time.Hour), true},
		{"unchanged with lowercase weak etag", `w/"v1"`, `w/"v1"`, mod, false},
		{"unchanged with unquoted etag", "v1", "v1", mod, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var chunkHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data, etag, modtime := v1, tc.etag1, mod
				if r.Header.Get("Range") != "bytes=0-0" {
					chunkHits.Add(1)
					etag, modtime = tc.etag2, tc.mod2
					if tc.wantErr {
						data = v2
					}
				}
				if etag != "" {
					w.Header().Set("ETag", etag)
				}
				http.ServeContent(w, r, "", modtime, bytes.NewReader(data))
			}))
			defer srv.Close()
			info, err := Probe(context.Background(), client(), srv.URL)
			if err != nil || !info.Ranged {
				t.Fatalf("info=%+v err=%v", info, err)
			}
			f := tmpFile(t)
			_, err = Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 1, ChunkSize: 4000, Track: &counter{}})
			if tc.wantErr {
				if !isHTTPError(err) || chunkHits.Load() != 1 {
					t.Fatalf("err=%v chunkHits=%d, want *httpx.Error with 1 chunk attempt", err, chunkHits.Load())
				}
				return
			}
			got, _ := os.ReadFile(f.Name())
			if err != nil || !bytes.Equal(got, v1) {
				t.Fatalf("err=%v, file matches=%v", err, bytes.Equal(got, v1))
			}
		})
	}
}

func TestRangeIgnoredMidDownloadFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testData(100))
	}))
	defer srv.Close()
	_, err := Download(context.Background(), client(), srv.URL, Info{Size: 100, Ranged: true}, tmpFile(t), Options{Concurrency: 2, Track: &counter{}})
	if !isHTTPError(err) {
		t.Fatalf("err=%v, want an *httpx.Error", err)
	}
}

func isHTTPError(err error) bool {
	var he *httpx.Error
	return errors.As(err, &he)
}

type cancelOnBytes struct {
	counter
	cancel context.CancelFunc
}

func (c *cancelOnBytes) AddBytes(n int64) {
	c.counter.AddBytes(n)
	if n > 0 {
		c.cancel()
	}
}

func holdOpen(w http.ResponseWriter, r *http.Request, head []byte) {
	_, _ = w.Write(head)
	w.(http.Flusher).Flush()
	<-r.Context().Done()
}

func TestUnknownSizeCancelKeepsReceivedBytes(t *testing.T) {
	data := testData(4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holdOpen(w, r, data)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f, c := tmpFile(t), &cancelOnBytes{cancel: cancel}
	n, err := Download(ctx, client(), srv.URL, Info{Size: progress.Unknown}, f, Options{Concurrency: 4, Track: c})
	if err != nil || n <= 0 {
		t.Fatalf("n=%d err=%v", n, err)
	}
	got, _ := os.ReadFile(f.Name())
	if int64(len(got)) != n || !bytes.Equal(got, data[:n]) || c.n.Load() != n {
		t.Fatalf("file has %d bytes, reported %d, want %d bytes of the stream", len(got), c.n.Load(), n)
	}
}

func TestUnknownSizeCancelWithNothingReceivedIsEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		holdOpen(w, r, nil)
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	f, c := tmpFile(t), &counter{}
	n, err := Download(ctx, client(), srv.URL, Info{Size: progress.Unknown}, f, Options{Track: c})
	if err != nil || n != 0 || c.n.Load() != 0 {
		t.Fatalf("n=%d reported=%d err=%v", n, c.n.Load(), err)
	}
}

// brokenStream answers its first request with the first prefix bytes of data and then
// drops the connection, and later requests with all of data.
func brokenStream(data []byte, prefix int, calls *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			conn, buf, _ := w.(http.Hijacker).Hijack()
			_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n")
			if prefix > 0 {
				_, _ = fmt.Fprintf(buf, "%x\r\n%s\r\n", prefix, data[:prefix])
			}
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		_, _ = w.Write(data)
	}))
}

func TestUnknownSizeBreakKeepsReceivedBytes(t *testing.T) {
	data := testData(4096)
	const prefix = 1000
	var calls atomic.Int32
	srv := brokenStream(data, prefix, &calls)
	defer srv.Close()
	f, c := tmpFile(t), &counter{}
	n, err := Download(context.Background(), client(), srv.URL, Info{Size: progress.Unknown}, f, Options{Track: c})
	var he *httpx.Error
	if !errors.As(err, &he) || n != prefix {
		t.Fatalf("n=%d err=%v, want %d bytes and an HTTP error", n, err, prefix)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data[:prefix]) || c.n.Load() != prefix || calls.Load() != 1 {
		t.Fatalf("file has %d bytes, reported %d, calls=%d; want the %d bytes received and no retry", len(got), c.n.Load(), calls.Load(), prefix)
	}
}

func TestUnknownSizeBreakBeforeAnyByteRetries(t *testing.T) {
	data := testData(4096)
	var calls atomic.Int32
	srv := brokenStream(data, 0, &calls)
	defer srv.Close()
	f, c := tmpFile(t), &counter{}
	n, err := Download(context.Background(), client(), srv.URL, Info{Size: progress.Unknown}, f, Options{Track: c})
	got, _ := os.ReadFile(f.Name())
	if err != nil || n != int64(len(data)) || !bytes.Equal(got, data) || c.n.Load() != n || calls.Load() != 2 {
		t.Fatalf("n=%d reported=%d len=%d calls=%d err=%v", n, c.n.Load(), len(got), calls.Load(), err)
	}
}

func TestKnownSizeCancelIsAnError(t *testing.T) {
	data := testData(4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "1000000")
		holdOpen(w, r, data)
	}))
	defer srv.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := tmpFile(t)
	_, err := Download(ctx, client(), srv.URL, Info{Size: 1000000}, f, Options{Track: &cancelOnBytes{cancel: cancel}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
}
