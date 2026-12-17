package e2e

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
)

// stallingServer answers every request with the first prefix bytes of data and then
// stops sending. With knownSize the response carries a Content-Length. Range is ignored.
func stallingServer(t *testing.T, data []byte, prefix int, knownSize bool, downloads *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" {
			downloads.Add(1)
		}
		if knownSize {
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		}
		_, _ = w.Write(data[:prefix])
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestReadStallPastTimeoutIsAnHTTPError(t *testing.T) {
	t.Parallel()
	var downloads atomic.Int32
	srv := stallingServer(t, randomData(64<<10), 1000, true, &downloads)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.bin")
	res := grabz(t, "--retries", "1", "--timeout", "300ms", "--progress", "json", "-o", out, srv.URL+"/v.bin")
	if res.code != 3 {
		t.Fatalf("code=%d, want 3; stderr=%s", res.code, res.stderr)
	}
	if e := eventsOfType(parseEvents(t, res.stdout), "error"); len(e) != 1 || e[0]["code"] != "http" {
		t.Errorf("error events: %v", e)
	}
	if n := downloads.Load(); n != 2 {
		t.Errorf("%d download requests, want the stall retried once", n)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("output written after a failed download")
	}
	noLeftovers(t, outDir)
}

func TestUnknownSizeReadStallKeepsData(t *testing.T) {
	t.Parallel()
	data := randomData(64 << 10)
	const prefix = 10000
	var downloads atomic.Int32
	srv := stallingServer(t, data, prefix, false, &downloads)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.bin")
	res := grabz(t, "--timeout", "300ms", "--progress", "json", "-o", out, srv.URL+"/v.bin")
	if res.code != 3 {
		t.Fatalf("code=%d, want 3; stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), data[:prefix]) {
		t.Fatal("output is not the bytes received before the stall")
	}
	if n := downloads.Load(); n != 1 {
		t.Errorf("%d download requests, want no retry after data arrived", n)
	}
	if e := eventsOfType(parseEvents(t, res.stdout), "error"); len(e) != 1 || e[0]["code"] != "http" {
		t.Errorf("error events: %v", e)
	}
	noLeftovers(t, outDir)
}
