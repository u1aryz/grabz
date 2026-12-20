package e2e

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// ffmpegTools returns ffmpeg and ffprobe, or skips the test when either is missing.
func ffmpegTools(t *testing.T) (ffmpeg, ffprobe string) {
	t.Helper()
	var err1, err2 error
	ffmpeg, err1 = exec.LookPath("ffmpeg")
	ffprobe, err2 = exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg/ffprobe not installed")
	}
	return ffmpeg, ffprobe
}

// genHLS has ffmpeg write a 6 second VOD HLS stream into dir/index.m3u8 and dir/seg*.ts.
// kind is "video", "audio" or "both". freq sets the audio tone.
func genHLS(t *testing.T, ffmpeg, dir, kind string, freq int) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // test directory
		t.Fatal(err)
	}
	args := []string{"-hide_banner", "-loglevel", "error", "-y"}
	if kind != "audio" {
		args = append(args, "-f", "lavfi", "-i", "testsrc=duration=6:size=160x120:rate=15")
	}
	if kind != "video" {
		args = append(args, "-f", "lavfi", "-i", "sine=frequency="+strconv.Itoa(freq)+":duration=6")
	}
	switch kind {
	case "video":
		args = append(args, "-an", "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "15", "-sc_threshold", "0")
	case "audio":
		args = append(args, "-vn", "-c:a", "aac")
	default:
		args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "15", "-sc_threshold", "0", "-c:a", "aac")
	}
	args = append(args, "-f", "hls", "-hls_time", "1", "-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(dir, "seg%d.ts"), filepath.Join(dir, "index.m3u8"))
	if out, err := exec.CommandContext(t.Context(), ffmpeg, args...).CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot generate the %s fixture: %v: %s", kind, err, out)
	}
}

// readSegments returns dir/seg0.ts, seg1.ts, ... in order.
func readSegments(t *testing.T, dir string) [][]byte {
	t.Helper()
	var out [][]byte
	for i := 0; ; i++ {
		b, err := os.ReadFile(filepath.Join(dir, "seg"+strconv.Itoa(i)+".ts"))
		if err != nil {
			break
		}
		out = append(out, b)
	}
	if len(out) == 0 {
		t.Fatal("fixture has no segments")
	}
	return out
}

// streamTypes returns the sorted codec types ffprobe finds in file, such as "audio,video".
func streamTypes(t *testing.T, ffprobe, file string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-show_entries", "stream=codec_type", "-of", "csv=p=0", file).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s: %v: %s", file, err, out)
	}
	types := strings.Fields(string(out))
	slices.Sort(types)
	return strings.Join(types, ",")
}

func formatName(t *testing.T, ffprobe, file string) string {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-show_entries", "format=format_name", "-of", "csv=p=0", file).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe %s: %v: %s", file, err, out)
	}
	return strings.TrimSpace(string(out))
}

func parseEvents(t *testing.T, stdout string) []map[string]any {
	t.Helper()
	var evs []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(stdout), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatalf("not JSON: %q", l)
		}
		evs = append(evs, ev)
	}
	return evs
}

func eventsOfType(evs []map[string]any, typ string) []map[string]any {
	var out []map[string]any
	for _, e := range evs {
		if e["type"] == typ {
			out = append(out, e)
		}
	}
	return out
}

func strs(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func noLeftovers(t *testing.T, dir string) {
	t.Helper()
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.Contains(e.Name(), ".part") {
			t.Errorf("temp file left behind: %s", e.Name())
		}
	}
}

func TestRemuxHLSTSToMP4(t *testing.T) {
	ffmpeg, ffprobe := ffmpegTools(t)
	dir := t.TempDir()
	genHLS(t, ffmpeg, filepath.Join(dir, "src"), "both", 440)
	srv := httptest.NewServer(http.FileServer(http.Dir(filepath.Join(dir, "src"))))
	defer srv.Close()
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.mp4")
	res := grabz(t, "--remux", "-o", out, srv.URL+"/index.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if got := streamTypes(t, ffprobe, out); got != "audio,video" {
		t.Fatalf("streams = %q", got)
	}
	if f := formatName(t, ffprobe, out); !strings.Contains(f, "mp4") {
		t.Fatalf("format = %q, want mp4", f)
	}
	noLeftovers(t, outDir)
}

func TestRemuxContainerComesFromOutputExtension(t *testing.T) {
	ffmpeg, ffprobe := ffmpegTools(t)
	dir := t.TempDir()
	genHLS(t, ffmpeg, filepath.Join(dir, "src"), "both", 440)
	srv := httptest.NewServer(http.FileServer(http.Dir(filepath.Join(dir, "src"))))
	defer srv.Close()
	mkv := filepath.Join(t.TempDir(), "v.mkv")
	if res := grabz(t, "--remux", "-o", mkv, srv.URL+"/index.m3u8"); res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if f := formatName(t, ffprobe, mkv); !strings.Contains(f, "matroska") {
		t.Fatalf("format = %q, want matroska", f)
	}
	if res := grabz(t, "--remux", "-o", filepath.Join(t.TempDir(), "noext"), srv.URL+"/index.m3u8"); res.code != 2 {
		t.Fatalf("-o without extension: code=%d stderr=%s", res.code, res.stderr)
	}
}

func TestRemuxDirect(t *testing.T) {
	ffmpeg, ffprobe := ffmpegTools(t)
	dir := t.TempDir()
	genHLS(t, ffmpeg, filepath.Join(dir, "src"), "both", 440)
	var ts []byte
	for _, s := range readSegments(t, filepath.Join(dir, "src")) {
		ts = append(ts, s...)
	}
	srv := rangeServer(ts, nil)
	defer srv.Close()
	outDir := t.TempDir()
	out := filepath.Join(outDir, "clip.mp4")
	res := grabz(t, "--remux", "-o", out, srv.URL+"/clip.ts")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if got := streamTypes(t, ffprobe, out); got != "audio,video" {
		t.Fatalf("streams = %q", got)
	}
	noLeftovers(t, outDir)
}

func TestRemuxMissingFFmpegFailsBeforeDownloading(t *testing.T) {
	files, _ := segs("seg", ".ts", 2)
	files["/index.m3u8"] = mediaPlaylist(2, "seg", ".ts", "")
	srv := newHLSServer(t, 0, files)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.mp4")
	res := run(t, srv, out, "--remux", "--ffmpeg", "/nonexistent/ffmpeg", "--progress", "json")
	if res.code != 5 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if n := len(srv.hits); n != 0 {
		t.Errorf("%d requests before the ffmpeg check", n)
	}
	evs := parseEvents(t, res.stdout)
	if e := evs[len(evs)-1]; e["type"] != "error" || e["code"] != "remux" {
		t.Fatalf("last event: %v", e)
	}
	noLeftovers(t, outDir)
}

// failingFFmpeg returns a fake ffmpeg that prints "Invalid data found" and fails.
func failingFFmpeg(t *testing.T) string {
	t.Helper()
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	fake := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(fake, []byte("#!/bin/sh\necho 'Invalid data found' >&2\nexit 1\n"), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
	return fake
}

func TestRemuxFailureShowsFFmpegStderr(t *testing.T) {
	fake := failingFFmpeg(t)
	files, _ := segs("seg", ".ts", 2)
	files["/index.m3u8"] = mediaPlaylist(2, "seg", ".ts", "")
	srv := newHLSServer(t, 0, files)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.mp4")
	res := run(t, srv, out, "--remux", "--ffmpeg", fake)
	if res.code != 5 || !strings.Contains(res.stderr, "Invalid data found") {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("output exists after a failed remux")
	}
	noLeftovers(t, outDir)
}

// audioMaster serves a master playlist whose variant has separate audio renditions.
// Each rendition is a fake byte stream; langs[i] has segments named a<i>_<n>.ts.
func audioMaster(t *testing.T, langs []string, defaultIdx int) (*hlsServer, map[string][]byte) {
	t.Helper()
	files := map[string]string{}
	content := map[string][]byte{}
	var b strings.Builder
	b.WriteString("#EXTM3U\n")
	for i, lang := range langs {
		def := "NO"
		if i == defaultIdx {
			def = "YES"
		}
		b.WriteString("#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"" + lang + "\",LANGUAGE=\"" + lang + "\",DEFAULT=" + def + ",AUTOSELECT=YES,URI=\"audio_" + lang + ".m3u8\"\n")
		prefix := "a" + lang + "_"
		for n := range 3 {
			seg := strings.Repeat(lang+strconv.Itoa(n), 200+n*10)
			files["/"+prefix+strconv.Itoa(n)+".ts"] = seg
			content[lang] = append(content[lang], seg...)
		}
		files["/audio_"+lang+".m3u8"] = mediaPlaylist(3, prefix, ".ts", "")
	}
	b.WriteString("#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=640x360,AUDIO=\"aud\"\nvideo.m3u8\n")
	files["/index.m3u8"] = b.String()
	files["/video.m3u8"] = mediaPlaylist(4, "v", ".ts", "")
	var video []byte
	for n := range 4 {
		seg := strings.Repeat("V"+strconv.Itoa(n), 300)
		files["/v"+strconv.Itoa(n)+".ts"] = seg
		video = append(video, seg...)
	}
	content["video"] = video
	return newHLSServer(t, 0, files), content
}

func TestSeparateAudioWithoutRemuxWritesTwoFilesAndWarns(t *testing.T) {
	srv, content := audioMaster(t, []string{"en"}, 0)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "show.ts")
	res := run(t, srv, out, "--progress", "json", "-j", "2")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), content["video"]) {
		t.Error("video file content mismatch")
	}
	audio := filepath.Join(outDir, "show.audio.ts")
	if !bytes.Equal(readFile(t, audio), content["en"]) {
		t.Error("audio file content mismatch")
	}
	noLeftovers(t, outDir)
	if !strings.Contains(res.stderr, "separate audio") {
		t.Errorf("no warning on stderr: %s", res.stderr)
	}
	evs := parseEvents(t, res.stdout)
	if w := eventsOfType(evs, "warning"); len(w) != 1 || !strings.Contains(w[0]["message"].(string), "separate audio") {
		t.Errorf("warning events: %v", w)
	}
	start := eventsOfType(evs, "start")[0]
	if got := strs(start["outputs"]); !slices.Equal(got, []string{out, audio}) || start["total_segments"] != float64(7) {
		t.Errorf("start: %v", start)
	}
	done := eventsOfType(evs, "done")[0]
	if got := strs(done["outputs"]); !slices.Equal(got, []string{out, audio}) || done["bytes"] != float64(len(content["video"])+len(content["en"])) {
		t.Errorf("done: %v", done)
	}
	if n := len(eventsOfType(evs, "progress")); n < 1 {
		t.Error("no progress event")
	}
	last := eventsOfType(evs, "progress")
	if p := last[len(last)-1]; p["completed_segments"] != float64(7) {
		t.Errorf("final progress: %v", p)
	}
}

func TestAudioLangSelectsRendition(t *testing.T) {
	srv, content := audioMaster(t, []string{"en", "ja", "fr"}, 0)
	for _, tc := range []struct {
		args []string
		want string
		warn bool
	}{
		{[]string{"--audio-lang", "ja"}, "ja", false},
		{[]string{"--audio-lang", "FR"}, "fr", false},
		{nil, "en", false},
		{[]string{"--audio-lang", "de"}, "en", true},
	} {
		outDir := t.TempDir()
		out := filepath.Join(outDir, "s.ts")
		res := run(t, srv, out, tc.args...)
		if res.code != 0 {
			t.Fatalf("%v: code=%d stderr=%s", tc.args, res.code, res.stderr)
		}
		if !bytes.Equal(readFile(t, filepath.Join(outDir, "s.audio.ts")), content[tc.want]) {
			t.Errorf("%v: audio is not the %s rendition", tc.args, tc.want)
		}
		if got := strings.Contains(res.stderr, "no audio rendition for language"); got != tc.warn {
			t.Errorf("%v: language warning = %v, want %v", tc.args, got, tc.warn)
		}
	}
}

func TestSeparateAudioRemuxMergesStreams(t *testing.T) {
	ffmpeg, ffprobe := ffmpegTools(t)
	dir := t.TempDir()
	genHLS(t, ffmpeg, filepath.Join(dir, "v"), "video", 0)
	genHLS(t, ffmpeg, filepath.Join(dir, "a"), "audio", 440)
	master := "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"en\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES,URI=\"a/index.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=500000,RESOLUTION=160x120,AUDIO=\"aud\"\nv/index.m3u8\n"
	if err := os.WriteFile(filepath.Join(dir, "master.m3u8"), []byte(master), 0o644); err != nil { //nolint:gosec // test fixture
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	outDir := t.TempDir()
	out := filepath.Join(outDir, "m.mp4")
	res := grabz(t, "--remux", "--progress", "json", "-j", "3", "-o", out, srv.URL+"/master.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if got := streamTypes(t, ffprobe, out); got != "audio,video" {
		t.Fatalf("streams = %q", got)
	}
	noLeftovers(t, outDir)
	ents, _ := os.ReadDir(outDir)
	if len(ents) != 1 {
		t.Errorf("want only the merged file, got %v", ents)
	}

	evs := parseEvents(t, res.stdout)
	var order []string
	for _, e := range evs {
		switch e["type"] {
		case "remux":
			order = append(order, "remux:"+e["status"].(string))
		case "done":
			order = append(order, "done")
		}
	}
	if want := []string{"remux:start", "remux:done", "done"}; !slices.Equal(order, want) {
		t.Fatalf("event order = %v, want %v", order, want)
	}
	if got := strs(eventsOfType(evs, "start")[0]["outputs"]); !slices.Equal(got, []string{out}) {
		t.Errorf("start outputs = %v", got)
	}
	if got := strs(eventsOfType(evs, "done")[0]["outputs"]); !slices.Equal(got, []string{out}) {
		t.Errorf("done outputs = %v", got)
	}
	progress := eventsOfType(evs, "progress")
	final := progress[len(progress)-1]
	if done := eventsOfType(evs, "done")[0]; final["downloaded_bytes"] != done["bytes"] || final["completed_segments"] != eventsOfType(evs, "start")[0]["total_segments"] {
		t.Errorf("final progress %v does not match done %v", final, done)
	}
}

// keptPart checks that a failed remux of a recording leaves the raw recording at part,
// named in a warning, without creating the output.
func keptPart(t *testing.T, res result, out, part string) []byte {
	t.Helper()
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Error("output exists after a failed remux")
	}
	var named bool
	for _, w := range eventsOfType(parseEvents(t, res.stdout), "warning") {
		named = named || strings.Contains(w["message"].(string), part)
	}
	if !named {
		t.Errorf("no warning names %s: %s", part, res.stdout)
	}
	return readFile(t, part)
}

func TestRemuxHandlesLeadingDashAndColonFilenames(t *testing.T) {
	ffmpeg, ffprobe := ffmpegTools(t)
	dir := t.TempDir()
	genHLS(t, ffmpeg, dir, "both", 440)
	if err := os.Link(filepath.Join(dir, "index.m3u8"), filepath.Join(dir, "-clip.m3u8")); err != nil {
		b := readFile(t, filepath.Join(dir, "index.m3u8"))
		if err := os.WriteFile(filepath.Join(dir, "-clip.m3u8"), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()

	runIn := func(workDir string, args ...string) result {
		cmd := exec.CommandContext(t.Context(), binary, args...)
		cmd.Dir = workDir
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		return result{out.String(), errb.String(), exitCode(t, err)}
	}

	dashDir := t.TempDir()
	res := runIn(dashDir, "--remux", srv.URL+"/-clip.m3u8")
	if res.code != 0 {
		t.Fatalf("leading dash: code=%d stderr=%s", res.code, res.stderr)
	}
	if got := streamTypes(t, ffprobe, filepath.Join(dashDir, "-clip.mp4")); got != "audio,video" {
		t.Fatalf("leading dash streams = %q", got)
	}
	noLeftovers(t, dashDir)

	if runtime.GOOS != "windows" {
		colonDir := t.TempDir()
		res = runIn(colonDir, "--remux", "-o", "12:30.mp4", srv.URL+"/index.m3u8")
		if res.code != 0 {
			t.Fatalf("colon: code=%d stderr=%s", res.code, res.stderr)
		}
		if got := streamTypes(t, ffprobe, filepath.Join(colonDir, "12:30.mp4")); got != "audio,video" {
			t.Fatalf("colon streams = %q", got)
		}
		noLeftovers(t, colonDir)
	}
}

func TestRemuxFailureKeepsLiveRecording(t *testing.T) {
	fake := failingFFmpeg(t)
	t.Parallel()
	segs := fakeSegments(4)
	srv := newLiveServer(t, segs, growing(4, 2, true))
	out := filepath.Join(t.TempDir(), "live.mp4")
	res := grabz(t, "--remux", "--ffmpeg", fake, "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
	if res.code != 5 {
		t.Fatalf("code=%d, want 5; stderr=%s", res.code, res.stderr)
	}
	if got := keptPart(t, res, out, out+".part"); !bytes.Equal(got, concat(segs)) {
		t.Fatalf("kept %d bytes, want the whole recording", len(got))
	}
}

func TestRemuxFailureKeepsInterruptedUnknownSizeDownload(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	fake := failingFFmpeg(t)
	t.Parallel()
	data := randomData(2 << 20)
	srv := endlessServer(t, "video/mp2t", data)
	out := filepath.Join(t.TempDir(), "v.mp4")
	cmd, wait := startGrabz(t, "--remux", "--ffmpeg", fake, "--progress", "json", "-o", out, srv.URL+"/v.ts")
	waitFor(t, "part file to grow", func() bool { return fileSize(out+".part") > 0 })
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	res := wait()
	if res.code != 5 {
		t.Fatalf("code=%d, want 5; stderr=%s", res.code, res.stderr)
	}
	if got := keptPart(t, res, out, out+".part"); len(got) == 0 || !bytes.HasPrefix(data, got) {
		t.Fatalf("kept %d bytes, want a non-empty prefix of the stream", len(got))
	}
}

func TestSecondSIGINTStopsARecordingRemux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	t.Parallel()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	fake := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\necho $$ > '" + pidFile + ".tmp'\nmv '" + pidFile + ".tmp' '" + pidFile + "'\nexec sleep 10\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
	segs := fakeSegments(20)
	srv := newLiveServer(t, segs, growing(20, 2, false))
	out := filepath.Join(t.TempDir(), "live.mp4")
	cmd, wait := startGrabz(t, "--remux", "--ffmpeg", fake, "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
	waitFor(t, "three segments", func() bool { return srv.segHits.Load() >= 3 })
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the remux to start", func() bool { return fileSize(pidFile) > 0 })
	pid, err := strconv.Atoi(strings.TrimSpace(string(readFile(t, pidFile))))
	if err != nil {
		t.Fatal(err)
	}
	ffmpeg, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ffmpeg.Kill() })
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	res := wait()
	if res.code != 130 {
		t.Fatalf("code=%d, want 130; stderr=%s", res.code, res.stderr)
	}
	waitFor(t, "ffmpeg to stop", func() bool { return ffmpeg.Signal(syscall.Signal(0)) != nil })
	if got := keptPart(t, res, out, out+".part"); len(got) == 0 || !bytes.HasPrefix(concat(segs), got) {
		t.Fatalf("kept %d bytes, want a non-empty prefix of the recording", len(got))
	}
}

func TestFirstSIGINTStopsEndlistRecordingRemux(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	t.Parallel()
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid")
	fake := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\necho $$ > '" + pidFile + ".tmp'\nmv '" + pidFile + ".tmp' '" + pidFile + "'\nexec sleep 2\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
	segs := fakeSegments(4)
	srv := newLiveServer(t, segs, growing(4, 2, true))
	out := filepath.Join(t.TempDir(), "live.mp4")
	cmd, wait := startGrabz(t, "--remux", "--ffmpeg", fake, "--progress", "json", "-o", out, srv.URL+"/live.m3u8")
	waitFor(t, "the remux to start", func() bool { return fileSize(pidFile) > 0 })
	pid, err := strconv.Atoi(strings.TrimSpace(string(readFile(t, pidFile))))
	if err != nil {
		t.Fatal(err)
	}
	ffmpeg, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ffmpeg.Kill() })
	if err := cmd.Process.Signal(syscall.SIGINT); err != nil {
		t.Fatal(err)
	}
	res := wait()
	if res.code != 130 {
		t.Fatalf("code=%d, want 130; stderr=%s", res.code, res.stderr)
	}
	waitFor(t, "ffmpeg to stop", func() bool { return ffmpeg.Signal(syscall.Signal(0)) != nil })
	if got := keptPart(t, res, out, out+".part"); !bytes.Equal(got, concat(segs)) {
		t.Fatalf("kept %d bytes, want the whole recording", len(got))
	}
}
