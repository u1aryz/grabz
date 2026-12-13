package direct

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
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
	if err != nil || info.Ranged || info.Size != 12 || string(info.Head) != "#EXTM3U" {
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
	if err := Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 4, ChunkSize: 100 << 10, Track: c}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) {
		t.Fatal("content mismatch")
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
	if err := Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 4, Track: c}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) || c.n.Load() != int64(len(data)) {
		t.Fatalf("mismatch: len=%d reported=%d", len(got), c.n.Load())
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
	if err := Download(context.Background(), client(), srv.URL, info, f, Options{Concurrency: 2, ChunkSize: 5000, Track: c}); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(f.Name())
	if !bytes.Equal(got, data) || c.n.Load() != 10000 {
		t.Fatalf("mismatch: reported=%d", c.n.Load())
	}
}

func TestRangeIgnoredMidDownloadFails(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(testData(100))
	}))
	defer srv.Close()
	err := Download(context.Background(), client(), srv.URL, Info{Size: 100, Ranged: true}, tmpFile(t), Options{Concurrency: 2, Track: &counter{}})
	if err == nil {
		t.Fatal("want error")
	}
}
