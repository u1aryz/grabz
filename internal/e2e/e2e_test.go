// Package e2e runs the built grabz binary against local HTTP servers.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

var binary string

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "grabz-e2e")
	if err != nil {
		panic(err)
	}
	binary = filepath.Join(dir, "grabz")
	if runtime.GOOS == "windows" {
		binary += ".exe"
	}
	build := exec.CommandContext(context.Background(), "go", "build", "-o", binary, "../../cmd/grabz")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		panic(string(out) + err.Error())
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

type result struct {
	stdout, stderr string
	code           int
}

func grabz(t *testing.T, args ...string) result {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), binary, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	return result{out.String(), errb.String(), exitCode(t, err)}
}

func exitCode(t *testing.T, err error) int {
	t.Helper()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return ee.ExitCode()
}

func randomData(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	// A leading # or UTF-8 BOM makes grabz sniff the body for a playlist.
	if b[0] == '#' || b[0] == 0xEF {
		b[0] = 0
	}
	return b
}

func readFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func rangeServer(data []byte, ranged *atomic.Int32) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") != "" && ranged != nil {
			ranged.Add(1)
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
}

func TestDirectWithRange(t *testing.T) {
	data := randomData(20<<20 + 17)
	var ranged atomic.Int32
	srv := rangeServer(data, &ranged)
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "sub", "v.mp4")
	res := grabz(t, "-j", "4", "-o", out, srv.URL+"/v.mp4")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if sha256.Sum256(readFile(t, out)) != sha256.Sum256(data) {
		t.Fatal("sha256 mismatch")
	}
	if n := ranged.Load(); n < 4 {
		t.Fatalf("only %d range requests; probe plus 3 chunks expected", n)
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part left behind")
	}
}

func TestDirectWithoutRangeWarnsAndSucceeds(t *testing.T) {
	data := randomData(3 << 20)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(data)
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "v.bin")
	res := grabz(t, "-j", "4", "-o", out, srv.URL+"/v")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "Range") {
		t.Fatalf("no Range warning on stderr: %s", res.stderr)
	}
	if !bytes.Equal(readFile(t, out), data) {
		t.Fatal("content mismatch")
	}
}

func TestJSONEvents(t *testing.T) {
	data := randomData(2 << 20)
	srv := rangeServer(data, nil)
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "v.mp4")
	res := grabz(t, "--progress", "json", "-o", out, srv.URL+"/v.mp4")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	var types []string
	var last map[string]any
	sc := bufio.NewScanner(strings.NewReader(res.stdout))
	for sc.Scan() {
		var ev map[string]any
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("stdout line is not JSON: %q", sc.Text())
		}
		if _, err := time.Parse(time.RFC3339, ev["time"].(string)); err != nil {
			t.Fatalf("bad time in %v", ev)
		}
		types = append(types, ev["type"].(string))
		last = ev
	}
	if len(types) < 3 || types[0] != "start" || types[len(types)-1] != "done" || types[len(types)-2] != "progress" {
		t.Fatalf("event sequence: %v", types)
	}
	outs, _ := last["outputs"].([]any)
	if len(outs) != 1 || outs[0] != out || last["bytes"] != float64(len(data)) {
		t.Fatalf("done event: %v", last)
	}
}

func TestJSONWarningsFollowTheStartEvent(t *testing.T) {
	noRange := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(randomData(1 << 10))
	}))
	defer noRange.Close()
	hls, _ := audioMaster(t, []string{"en"}, 0)
	for name, args := range map[string][]string{
		"direct without Range": {"-j", "4", noRange.URL + "/v"},
		"hls separate audio":   {"--audio-lang", "de", hls.URL + "/index.m3u8"},
	} {
		out := filepath.Join(t.TempDir(), "v.ts")
		res := grabz(t, append([]string{"--progress", "json", "-o", out}, args...)...)
		evs := parseEvents(t, res.stdout)
		if res.code != 0 || evs[0]["type"] != "start" || len(eventsOfType(evs, "warning")) == 0 {
			t.Errorf("%s: code=%d first event %v, %d warnings", name, res.code, evs[0], len(eventsOfType(evs, "warning")))
		}
	}
}

func TestRetryOn404ThenSuccess(t *testing.T) {
	data := randomData(1 << 20)
	var served atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if served.Add(1) == 1 {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "v.mp4")
	res := grabz(t, "--retries", "3", "-o", out, srv.URL+"/v.mp4")
	if res.code != 0 || !bytes.Equal(readFile(t, out), data) {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
}

func TestExitCodes(t *testing.T) {
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer fail.Close()
	dir := t.TempDir()

	for _, j := range []string{"0", "65"} {
		if res := grabz(t, "-j", j, "-o", filepath.Join(dir, "a"), fail.URL); res.code != 2 {
			t.Errorf("-j %s: code=%d", j, res.code)
		}
	}

	res := grabz(t, "--retries", "1", "--progress", "json", "-o", filepath.Join(dir, "b"), fail.URL+"/v.mp4")
	if res.code != 3 || !strings.Contains(res.stdout, `"code":"http"`) {
		t.Errorf("persistent 500: code=%d stdout=%s", res.code, res.stdout)
	}
	if _, err := os.Stat(filepath.Join(dir, "b.part")); !os.IsNotExist(err) {
		t.Error(".part left after failure")
	}
}

func TestExistingFileNeedsForce(t *testing.T) {
	data := randomData(1 << 20)
	srv := rangeServer(data, nil)
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "v.mp4")
	if err := os.WriteFile(out, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	if res := grabz(t, "-o", out, srv.URL+"/v.mp4"); res.code != 2 || !strings.Contains(res.stderr, "--force") {
		t.Fatalf("without -f: code=%d stderr=%s", res.code, res.stderr)
	}
	if string(readFile(t, out)) != "old" {
		t.Fatal("existing file was modified")
	}
	if res := grabz(t, "-f", "-o", out, srv.URL+"/v.mp4"); res.code != 0 {
		t.Fatalf("with -f: code=%d stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), data) {
		t.Fatal("-f did not overwrite")
	}
}

func TestSIGINTRemovesPartAndExits130(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	data := randomData(20 << 20)
	blocked := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Range") == "bytes=0-0" {
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
			return
		}
		select {
		case blocked <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "v.mp4")
	cmd := exec.CommandContext(t.Context(), binary, "-o", out, srv.URL+"/v.mp4")
	var errb bytes.Buffer
	cmd.Stderr = &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-blocked:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("download never started")
	}
	if _, err := os.Stat(out + ".part"); err != nil {
		t.Fatalf(".part should exist mid-download: %v", err)
	}
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if code := exitCode(t, err); code != 130 {
			t.Fatalf("code=%d stderr=%s", code, errb.String())
		}
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("did not exit after SIGINT")
	}
	for _, p := range []string{out, out + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", p)
		}
	}
}
