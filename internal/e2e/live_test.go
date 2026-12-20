package e2e

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// liveWindow is the part of a live stream one playlist load shows.
type liveWindow struct {
	first, end int  // sequence numbers first..end-1
	ended      bool // adds EXT-X-ENDLIST
}

// liveServer serves seg<n>.ts and a playlist whose window comes from window(poll),
// where poll counts playlist loads from 0.
type liveServer struct {
	*httptest.Server
	polls   atomic.Int32
	segHits atomic.Int32
}

func newLiveServer(t *testing.T, segments [][]byte, window func(poll int) liveWindow) *liveServer {
	t.Helper()
	s := &liveServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live.m3u8" {
			win := window(int(s.polls.Add(1)) - 1)
			var b strings.Builder
			fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:%d\n", win.first)
			for i := win.first; i < win.end; i++ {
				fmt.Fprintf(&b, "#EXTINF:1,\nseg%d.ts\n", i)
			}
			if win.ended {
				b.WriteString("#EXT-X-ENDLIST\n")
			}
			_, _ = w.Write([]byte(b.String()))
			return
		}
		var i int
		if _, err := fmt.Sscanf(r.URL.Path, "/seg%d.ts", &i); err != nil || i >= len(segments) {
			http.NotFound(w, r)
			return
		}
		s.segHits.Add(1)
		_, _ = w.Write(segments[i])
	}))
	t.Cleanup(s.Close)
	return s
}

// growing reveals start segments on the first load and one more per load, up to all.
func growing(total, start int, endlist bool) func(int) liveWindow {
	return func(poll int) liveWindow {
		n := min(start+poll, total)
		return liveWindow{end: n, ended: endlist && n == total}
	}
}

func fakeSegments(n int) [][]byte {
	out := make([][]byte, n)
	for i := range out {
		out[i] = bytes.Repeat([]byte{byte('A' + i)}, 300+i*11)
	}
	return out
}

func concat(segs [][]byte) []byte { return bytes.Join(segs, nil) }

func TestLiveGrowsUntilEndlist(t *testing.T) {
	t.Parallel()
	segs := fakeSegments(5)
	srv := newLiveServer(t, segs, growing(5, 2, true))
	out := filepath.Join(t.TempDir(), "live.ts")
	res := grabz(t, "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), concat(segs)) {
		t.Fatal("output is not every segment once, in order")
	}
	if n := srv.segHits.Load(); n != 5 {
		t.Errorf("%d segment requests, want 5 (no re-downloads)", n)
	}
	evs := parseEvents(t, res.stdout)
	start := eventsOfType(evs, "start")[0]
	if start["live"] != true || start["total_segments"] != nil || start["kind"] != "hls" {
		t.Errorf("start: %v", start)
	}
	done := eventsOfType(evs, "done")[0]
	if done["bytes"] != float64(len(concat(segs))) || !slices.Equal(strs(done["outputs"]), []string{out}) {
		t.Errorf("done: %v", done)
	}
	for _, p := range eventsOfType(evs, "progress") {
		if p["total_segments"] != nil {
			t.Errorf("live progress has total_segments: %v", p)
		}
	}
	if strings.Contains(res.stderr, "ignoring -j") {
		t.Errorf("warned about a -j the user did not pass: %s", res.stderr)
	}
}

func TestLiveDuration(t *testing.T) {
	t.Parallel()
	segs := fakeSegments(20)
	srv := newLiveServer(t, segs, growing(20, 2, false))
	out := filepath.Join(t.TempDir(), "live.ts")
	began := time.Now()
	res := grabz(t, "-j", "8", "--duration", "2500ms", "-o", out, srv.URL+"/live.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if !strings.Contains(res.stderr, "ignoring -j 8") {
		t.Errorf("no warning that -j is ignored: %s", res.stderr)
	}
	if d := time.Since(began); d > 10*time.Second {
		t.Errorf("recording took %v", d)
	}
	got := readFile(t, out)
	if len(got) == 0 || !bytes.HasPrefix(concat(segs), got) || len(got) >= len(concat(segs)) {
		t.Fatalf("got %d bytes, want a proper non-empty prefix of the stream", len(got))
	}
	noLeftovers(t, filepath.Dir(out))
}

func TestLiveWarnsWhenSegmentsLeaveTheWindow(t *testing.T) {
	t.Parallel()
	segs := fakeSegments(7)
	srv := newLiveServer(t, segs, func(poll int) liveWindow {
		if poll == 0 {
			return liveWindow{first: 0, end: 2}
		}
		return liveWindow{first: 5, end: 7, ended: true}
	})
	out := filepath.Join(t.TempDir(), "live.ts")
	res := grabz(t, "-j", "1", "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if want := concat([][]byte{segs[0], segs[1], segs[5], segs[6]}); !bytes.Equal(readFile(t, out), want) {
		t.Fatal("output must hold the segments seen, skipping the lost ones")
	}
	w := eventsOfType(parseEvents(t, res.stdout), "warning")
	if len(w) != 1 || !strings.Contains(w[0]["message"].(string), "3 segment") {
		t.Fatalf("warnings: %v", w)
	}
}

// startGrabz starts the binary and returns a function that waits for it.
func startGrabz(t *testing.T, args ...string) (cmd *exec.Cmd, wait func() result) {
	t.Helper()
	cmd = exec.CommandContext(t.Context(), binary, args...)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	return cmd, func() result {
		t.Helper()
		select {
		case err := <-done:
			return result{out.String(), errb.String(), exitCode(t, err)}
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			t.Fatal("grabz did not exit after SIGINT")
			return result{}
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestLiveSignalFinalizesAndExitsZero(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal delivery is not supported on Windows")
	}
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGINT, syscall.SIGTERM} {
		t.Run(sig.String(), func(t *testing.T) {
			t.Parallel()
			segs := fakeSegments(20)
			srv := newLiveServer(t, segs, growing(20, 2, false))
			outDir := t.TempDir()
			out := filepath.Join(outDir, "live.ts")
			cmd, wait := startGrabz(t, "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
			waitFor(t, "three segments", func() bool { return srv.segHits.Load() >= 3 })
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			res := wait()
			if res.code != 0 {
				t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
			}
			got := readFile(t, out)
			if len(got) == 0 || !bytes.HasPrefix(concat(segs), got) {
				t.Fatalf("output (%d bytes) is not a prefix of the stream", len(got))
			}
			noLeftovers(t, outDir)
			evs := parseEvents(t, res.stdout)
			if len(eventsOfType(evs, "done")) != 1 || len(eventsOfType(evs, "error")) != 0 {
				t.Errorf("want one done and no error event: %v", evs[len(evs)-1])
			}
		})
	}
}

func TestLiveSIGINTRemuxProducesPlayableMP4(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	ffmpeg, ffprobe := ffmpegTools(t)
	t.Parallel()
	src := filepath.Join(t.TempDir(), "src")
	genHLS(t, ffmpeg, src, "both", 440)
	srv := newLiveServer(t, readSegments(t, src), growing(6, 2, false))
	outDir := t.TempDir()
	out := filepath.Join(outDir, "live.mp4")
	cmd, wait := startGrabz(t, "--remux", "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
	waitFor(t, "three segments", func() bool { return srv.segHits.Load() >= 3 })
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
	var remuxEvents int
	for _, e := range parseEvents(t, res.stdout) {
		if e["type"] == "remux" {
			remuxEvents++
		}
	}
	if remuxEvents != 2 {
		t.Errorf("remux events = %d, want start and done", remuxEvents)
	}
}

func TestLiveSeparateAudioStopsOnEndlist(t *testing.T) {
	t.Parallel()
	vsegs, asegs := fakeSegments(4), fakeSegments(4)
	for i := range asegs {
		asegs[i] = bytes.ToLower(asegs[i])
	}
	mux := http.NewServeMux()
	for name, segs := range map[string][][]byte{"v": vsegs, "a": asegs} {
		srv := newLiveServer(t, segs, growing(4, 2, true))
		mux.Handle("/"+name+"/", http.StripPrefix("/"+name, srv.Config.Handler))
	}
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"en\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES,URI=\"a/live.m3u8\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=900000,AUDIO=\"aud\"\nv/live.m3u8\n"))
	})
	front := httptest.NewServer(mux)
	defer front.Close()
	outDir := t.TempDir()
	out := filepath.Join(outDir, "live.ts")
	res := grabz(t, "-j", "2", "-o", out, front.URL+"/master.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), concat(vsegs)) {
		t.Error("video mismatch")
	}
	if !bytes.Equal(readFile(t, filepath.Join(outDir, "live.audio.ts")), concat(asegs)) {
		t.Error("audio mismatch")
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Error(".part left behind")
	}
}

func TestLiveSeparateAudioOmitsUnrecordedTrack(t *testing.T) {
	t.Run("raw", func(t *testing.T) {
		t.Parallel()
		vsegs := fakeSegments(2)
		videoDone := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"en\",LANGUAGE=\"en\",DEFAULT=YES,URI=\"a/live.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=900000,AUDIO=\"aud\"\nv/live.m3u8\n"))
		})
		mux.HandleFunc("/v/live.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nseg0.ts\n"))
		})
		mux.HandleFunc("/v/seg0.ts", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(vsegs[0])
			select {
			case <-videoDone:
			default:
				close(videoDone)
			}
		})
		mux.HandleFunc("/a/live.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nseg0.ts\n"))
		})
		mux.HandleFunc("/a/seg0.ts", func(w http.ResponseWriter, _ *http.Request) {
			<-videoDone
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusForbidden)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		outDir := t.TempDir()
		out := filepath.Join(outDir, "live.ts")
		res := grabz(t, "--retries", "0", "--progress", "json", "-o", out, srv.URL+"/master.m3u8")
		if res.code != 3 {
			t.Fatalf("code=%d, want 3; stderr=%s", res.code, res.stderr)
		}
		if !bytes.Equal(readFile(t, out), vsegs[0]) {
			t.Fatal("video mismatch")
		}
		if _, err := os.Stat(filepath.Join(outDir, "live.audio.ts")); !os.IsNotExist(err) {
			t.Error("empty audio track must not be committed")
		}
		noLeftovers(t, outDir)
		evs := parseEvents(t, res.stdout)
		if done := eventsOfType(evs, "done"); len(done) != 1 || !slices.Equal(strs(done[0]["outputs"]), []string{out}) {
			t.Errorf("done events = %v", done)
		}
	})

	t.Run("remux", func(t *testing.T) {
		ffmpeg, ffprobe := ffmpegTools(t)
		t.Parallel()
		dir := t.TempDir()
		genHLS(t, ffmpeg, dir, "video", 0)
		vsegs := readSegments(t, dir)
		videoDone := make(chan struct{})
		mux := http.NewServeMux()
		mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"en\",LANGUAGE=\"en\",DEFAULT=YES,URI=\"a/live.m3u8\"\n" +
				"#EXT-X-STREAM-INF:BANDWIDTH=900000,AUDIO=\"aud\"\nv/live.m3u8\n"))
		})
		mux.HandleFunc("/v/live.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nseg0.ts\n"))
		})
		mux.HandleFunc("/v/seg0.ts", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write(vsegs[0])
			select {
			case <-videoDone:
			default:
				close(videoDone)
			}
		})
		mux.HandleFunc("/a/live.m3u8", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nseg0.ts\n"))
		})
		mux.HandleFunc("/a/seg0.ts", func(w http.ResponseWriter, _ *http.Request) {
			<-videoDone
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusForbidden)
		})
		srv := httptest.NewServer(mux)
		defer srv.Close()

		outDir := t.TempDir()
		out := filepath.Join(outDir, "live.mp4")
		res := grabz(t, "--retries", "0", "--remux", "-o", out, srv.URL+"/master.m3u8")
		if res.code != 3 {
			t.Fatalf("code=%d, want 3; stderr=%s", res.code, res.stderr)
		}
		if got := streamTypes(t, ffprobe, out); got != "video" {
			t.Fatalf("streams = %q, want video", got)
		}
		noLeftovers(t, outDir)
	})
}

func TestLiveKeepsRecordingWhenPlaylistFailsMidStream(t *testing.T) {
	t.Parallel()
	segs := fakeSegments(6)
	live := newLiveServer(t, segs, growing(6, 2, false))
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live.m3u8" && live.polls.Load() >= 3 {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		live.Config.Handler.ServeHTTP(w, r)
	}))
	defer front.Close()
	outDir := t.TempDir()
	out := filepath.Join(outDir, "live.ts")
	res := grabz(t, "--retries", "1", "--progress", "json", "-o", out, front.URL+"/live.m3u8")
	if res.code != 3 {
		t.Fatalf("code=%d, want 3; stderr=%s", res.code, res.stderr)
	}
	if want := concat(segs[:4]); !bytes.Equal(readFile(t, out), want) {
		t.Fatalf("output is not the 4 segments recorded before the failure")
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
	if done := eventsOfType(evs, "done")[0]; !slices.Equal(strs(done["outputs"]), []string{out}) {
		t.Errorf("done: %v", done)
	}
	if e := eventsOfType(evs, "error")[0]; e["code"] != "http" {
		t.Errorf("error: %v", e)
	}
}

func TestLiveKeepsRecordingWhenPlaylistTurnsUnusable(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, playlist, code string
		exit                 int
	}{
		{"not a playlist", "<html>maintenance</html>", "internal", 1},
		{"SAMPLE-AES", "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:4\n" +
			"#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"k\"\n#EXTINF:1,\nseg4.ts\n", "unsupported", 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			segs := fakeSegments(6)
			live := newLiveServer(t, segs, growing(6, 2, false))
			front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/live.m3u8" && live.polls.Load() >= 3 {
					_, _ = w.Write([]byte(tc.playlist))
					return
				}
				live.Config.Handler.ServeHTTP(w, r)
			}))
			defer front.Close()
			outDir := t.TempDir()
			out := filepath.Join(outDir, "live.ts")
			res := grabz(t, "--progress", "json", "-o", out, front.URL+"/live.m3u8")
			if res.code != tc.exit {
				t.Fatalf("code=%d, want %d; stderr=%s", res.code, tc.exit, res.stderr)
			}
			if want := concat(segs[:4]); !bytes.Equal(readFile(t, out), want) {
				t.Fatalf("output is not the 4 segments recorded before the failure")
			}
			noLeftovers(t, outDir)
			evs := parseEvents(t, res.stdout)
			var warned bool
			for _, w := range eventsOfType(evs, "warning") {
				warned = warned || strings.Contains(w["message"].(string), "stopped early")
			}
			if !warned || len(eventsOfType(evs, "done")) != 1 {
				t.Fatalf("want a stopped-early warning and one done: %v", evs)
			}
			if e := eventsOfType(evs, "error"); len(e) != 1 || e[0]["code"] != tc.code {
				t.Errorf("error events: %v, want code %q", e, tc.code)
			}
		})
	}
}

func TestLiveFailureWithNothingRecordedIsPlainError(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "live.ts")
	res := grabz(t, "--retries", "0", "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
	if res.code != 3 || len(eventsOfType(parseEvents(t, res.stdout), "done")) != 0 {
		t.Fatalf("code=%d stdout=%s", res.code, res.stdout)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("output exists")
	}
}

// stalledLiveServer serves a live playlist whose only segment never finishes; segment
// is signalled when its request arrives.
func stalledLiveServer(t *testing.T) (srv *httptest.Server, segment <-chan struct{}) {
	t.Helper()
	ch := make(chan struct{}, 1)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/live.m3u8" {
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\nseg0.ts\n"))
			return
		}
		select {
		case ch <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv, ch
}

func TestLiveEndingBeforeAnySegment(t *testing.T) {
	t.Parallel()
	t.Run("duration", func(t *testing.T) {
		t.Parallel()
		srv, _ := stalledLiveServer(t)
		outDir := t.TempDir()
		out := filepath.Join(outDir, "live.ts")
		if res := grabz(t, "--duration", "300ms", "-o", out, srv.URL+"/live.m3u8"); res.code != 1 {
			t.Fatalf("code=%d, want 1; stderr=%s", res.code, res.stderr)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Error("output exists")
		}
		noLeftovers(t, outDir)
	})
	t.Run("SIGINT", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("SIGINT delivery is not supported on Windows")
		}
		t.Parallel()
		srv, segment := stalledLiveServer(t)
		outDir := t.TempDir()
		out := filepath.Join(outDir, "live.ts")
		cmd, wait := startGrabz(t, "-o", out, srv.URL+"/live.m3u8")
		<-segment
		if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
			t.Fatal(err)
		}
		if res := wait(); res.code != 130 {
			t.Fatalf("code=%d, want 130; stderr=%s", res.code, res.stderr)
		}
		if _, err := os.Stat(out); !os.IsNotExist(err) {
			t.Error("output exists")
		}
		noLeftovers(t, outDir)
	})
}
