package e2e

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func endlessServer(t *testing.T, contentType string, data []byte) *httptest.Server {
	t.Helper()
	const chunk = 8 << 10
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		w.(http.Flusher).Flush()
		for rest := data; len(rest) > 0; rest = rest[min(chunk, len(rest)):] {
			if _, err := w.Write(rest[:min(chunk, len(rest))]); err != nil {
				return
			}
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
				return
			case <-time.After(5 * time.Millisecond):
			}
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv
}

func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return -1
	}
	return fi.Size()
}

func TestSIGINTKeepsUnknownSizeDirectDownload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	t.Parallel()
	data := randomData(2 << 20)
	srv := endlessServer(t, "application/octet-stream", data)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.bin")
	cmd, wait := startGrabz(t, "--progress", "json", "-o", out, srv.URL+"/v.bin")
	waitFor(t, "part file to grow", func() bool { return fileSize(out+".part") > 0 })
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	res := wait()
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	got := readFile(t, out)
	if len(got) == 0 || !bytes.HasPrefix(data, got) {
		t.Fatalf("output (%d bytes) is not a non-empty prefix of the stream", len(got))
	}
	noLeftovers(t, outDir)
	evs := parseEvents(t, res.stdout)
	if len(eventsOfType(evs, "done")) != 1 || len(eventsOfType(evs, "error")) != 0 {
		t.Fatalf("want one done and no error event: %v", evs[len(evs)-1])
	}
	if done := eventsOfType(evs, "done")[0]; done["bytes"] != float64(len(got)) {
		t.Errorf("done.bytes = %v, want %d", done["bytes"], len(got))
	}
	var warned bool
	for _, w := range eventsOfType(evs, "warning") {
		warned = warned || strings.Contains(w["message"].(string), "interrupted")
	}
	if !warned {
		t.Errorf("no interrupted warning: %v", eventsOfType(evs, "warning"))
	}
}

func TestSIGINTUnknownSizeDirectRemux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	ffmpeg, ffprobe := ffmpegTools(t)
	t.Parallel()
	src := filepath.Join(t.TempDir(), "src")
	genHLS(t, ffmpeg, src, "both", 440)
	ts := concat(readSegments(t, src))
	srv := endlessServer(t, "video/mp2t", ts)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.mp4")
	cmd, wait := startGrabz(t, "--remux", "--progress", "json", "-o", out, srv.URL+"/v.ts")
	waitFor(t, "the whole stream", func() bool { return fileSize(out+".part") == int64(len(ts)) })
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	res := wait()
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if got := streamTypes(t, ffprobe, out); got != "audio,video" {
		t.Fatalf("streams = %q", got)
	}
	noLeftovers(t, outDir)
	var statuses []string
	for _, e := range eventsOfType(parseEvents(t, res.stdout), "remux") {
		statuses = append(statuses, e["status"].(string))
	}
	if strings.Join(statuses, ",") != "start,done" {
		t.Errorf("remux events = %v, want start and done", statuses)
	}
}

func TestUnknownSizeDirectKeepsDataWhenTheStreamBreaks(t *testing.T) {
	t.Parallel()
	data := randomData(64 << 10)
	const prefix = 10000
	var downloads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "" && downloads.Add(1) == 1 {
			conn, buf, _ := w.(http.Hijacker).Hijack()
			_, _ = fmt.Fprintf(buf, "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n", prefix, data[:prefix])
			_ = buf.Flush()
			_ = conn.Close()
			return
		}
		w.(http.Flusher).Flush()
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.bin")
	res := grabz(t, "--progress", "json", "-o", out, srv.URL+"/v.bin")
	if res.code != 3 {
		t.Fatalf("code=%d, want 3; stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), data[:prefix]) {
		t.Fatal("output is not the bytes received before the break")
	}
	if n := downloads.Load(); n != 1 {
		t.Errorf("%d download requests, want no retry after data arrived", n)
	}
	noLeftovers(t, outDir)
	evs := parseEvents(t, res.stdout)
	var order []string
	for _, e := range evs {
		if ty := e["type"].(string); ty == "done" || ty == "error" || ty == "warning" {
			order = append(order, ty)
		}
	}
	if len(order) < 3 || !slices.Equal(order[len(order)-3:], []string{"warning", "done", "error"}) {
		t.Fatalf("event order = %v", order)
	}
	if e := eventsOfType(evs, "error")[0]; e["code"] != "http" {
		t.Errorf("error: %v", e)
	}
}
