package e2e

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// hlsServer serves fixed byte bodies by path, with optional random latency, and records hits.
type hlsServer struct {
	*httptest.Server
	mu    sync.Mutex
	hits  []string
	files map[string][]byte
}

func newHLSServer(t *testing.T, jitter time.Duration, files map[string]string) *hlsServer {
	t.Helper()
	s := &hlsServer{files: map[string][]byte{}}
	for p, body := range files {
		s.files[p] = []byte(body)
	}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits = append(s.hits, r.URL.Path)
		body, ok := s.files[r.URL.Path]
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		if jitter > 0 {
			time.Sleep(time.Duration(rand.Int64N(int64(jitter))))
		}
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(body))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *hlsServer) hit(prefix string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.hits {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	return n
}

// segs returns n distinct segments named prefix0..prefixN-1 and their concatenation.
func segs(prefix, ext string, n int) (files map[string]string, concat []byte) {
	files = map[string]string{}
	for i := range n {
		b := bytes.Repeat([]byte{byte(i + 1)}, 500+i*37)
		files[fmt.Sprintf("/%s%d%s", prefix, i, ext)] = string(b)
		concat = append(concat, b...)
	}
	return files, concat
}

func mediaPlaylist(n int, prefix, ext, extra string) string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n" + extra)
	for i := range n {
		fmt.Fprintf(&b, "#EXTINF:2,\n%s%d%s\n", prefix, i, ext)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

func run(t *testing.T, srv *hlsServer, out string, args ...string) result {
	t.Helper()
	return grabz(t, append(args, "-o", out, srv.URL+"/index.m3u8")...)
}

func TestHLSTSOrderedWithParallelJitter(t *testing.T) {
	files, want := segs("seg", ".ts", 40)
	files["/index.m3u8"] = mediaPlaylist(40, "seg", ".ts", "")
	srv := newHLSServer(t, 40*time.Millisecond, files)
	out := filepath.Join(t.TempDir(), "v.ts")
	res := run(t, srv, out, "-j", "4")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), want) {
		t.Fatal("output is not the segments concatenated in order")
	}
	if _, err := os.Stat(out + ".part"); !os.IsNotExist(err) {
		t.Fatal(".part left behind")
	}
}

func masterFixture(t *testing.T) (*hlsServer, map[string][]byte) {
	t.Helper()
	files := map[string]string{
		"/index.m3u8": `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=640x360,CODECS="avc1.42c01e"
v360/p.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2800000,RESOLUTION=1280x720
v720/p.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=6000000,RESOLUTION=1920x1080
v1080/p.m3u8
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=99000000,RESOLUTION=1920x1080,URI="iframe.m3u8"
`,
	}
	content := map[string][]byte{}
	for _, v := range []string{"v360", "v720", "v1080"} {
		files["/"+v+"/p.m3u8"] = mediaPlaylist(3, "s", ".ts", "")
		for i := range 3 {
			seg := v + strings.Repeat(string(rune('a'+i)), 400)
			files[fmt.Sprintf("/%s/s%d.ts", v, i)] = seg
			content[v] = append(content[v], seg...)
		}
	}
	return newHLSServer(t, 0, files), content
}

func TestHLSMasterQualitySelection(t *testing.T) {
	srv, content := masterFixture(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "v1080"},
		{[]string{"--quality", "best"}, "v1080"},
		{[]string{"--quality", "720"}, "v720"},
		{[]string{"--quality", "worst"}, "v360"},
	} {
		out := filepath.Join(t.TempDir(), "v.ts")
		res := run(t, srv, out, tc.args...)
		if res.code != 0 {
			t.Fatalf("%v: code=%d stderr=%s", tc.args, res.code, res.stderr)
		}
		if !bytes.Equal(readFile(t, out), content[tc.want]) {
			t.Errorf("%v: wrong variant downloaded (want %s)", tc.args, tc.want)
		}
	}
	if srv.hit("/iframe") != 0 {
		t.Error("I-frame playlist was requested")
	}
}

func TestHLSListText(t *testing.T) {
	srv, _ := masterFixture(t)
	res := grabz(t, "--list", "--quality", "720", srv.URL+"/index.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	for _, want := range []string{"640x360", "1280x720", "1920x1080", "900 kbps", "avc1.42c01e", "/v720/p.m3u8"} {
		if !strings.Contains(res.stdout, want) {
			t.Errorf("missing %q in:\n%s", want, res.stdout)
		}
	}
	if strings.Contains(res.stdout, "iframe") {
		t.Error("I-frame variant listed")
	}
	var marked string
	for _, l := range strings.Split(res.stdout, "\n") {
		if strings.HasPrefix(l, "*") {
			marked = l
		}
	}
	if !strings.Contains(marked, "1280x720") {
		t.Errorf("selected row = %q", marked)
	}
	if srv.hit("/v") != 0 {
		t.Error("--list must not fetch media playlists or segments")
	}
}

func TestHLSListJSON(t *testing.T) {
	srv, _ := masterFixture(t)
	res := grabz(t, "--list", "--progress", "json", srv.URL+"/index.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	var ev struct {
		Type     string
		Time     string
		Variants []struct {
			Index     int
			URL       string
			Bandwidth int
			Height    int
			Selected  bool
		}
	}
	if err := json.Unmarshal([]byte(res.stdout), &ev); err != nil || strings.Count(strings.TrimSpace(res.stdout), "\n") != 0 {
		t.Fatalf("stdout is not one JSON line: %q (%v)", res.stdout, err)
	}
	if ev.Type != "list" || len(ev.Variants) != 3 || ev.Variants[2].Height != 1080 || !ev.Variants[2].Selected || ev.Variants[0].Selected {
		t.Fatalf("event: %+v", ev)
	}
}

func TestHLSFMP4WithInit(t *testing.T) {
	files, body := segs("seg", ".m4s", 5)
	files["/init.mp4"] = "INITBOX"
	files["/index.m3u8"] = mediaPlaylist(5, "seg", ".m4s", "#EXT-X-MAP:URI=\"init.mp4\"\n")
	srv := newHLSServer(t, 10*time.Millisecond, files)
	out := filepath.Join(t.TempDir(), "v.mp4")
	if res := run(t, srv, out, "-j", "3"); res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if !bytes.Equal(readFile(t, out), append([]byte("INITBOX"), body...)) {
		t.Fatal("fMP4 output must be init followed by segments")
	}
	if srv.hit("/init.mp4") != 1 {
		t.Errorf("init fetched %d times", srv.hit("/init.mp4"))
	}
	// default extension for fMP4 is .mp4
	dir := t.TempDir()
	if res := grabz(t, "-o", filepath.Join(dir, "x.mp4"), srv.URL+"/index.m3u8"); res.code != 0 {
		t.Fatal(res.stderr)
	}
}

func TestHLSDefaultExtensions(t *testing.T) {
	files, _ := segs("seg", ".ts", 2)
	files["/index.m3u8"] = mediaPlaylist(2, "seg", ".ts", "")
	srv := newHLSServer(t, 0, files)
	dir := t.TempDir()
	cmd := exec.CommandContext(t.Context(), binary, srv.URL+"/index.m3u8")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(dir, "index.ts")); err != nil {
		t.Fatalf("default output index.ts missing: %v", err)
	}
}

func pkcs7Encrypt(t *testing.T, plain, key []byte, iv [16]byte) []byte {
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

func TestHLSAES128(t *testing.T) {
	key := []byte("0123456789abcdef")
	explicit := [16]byte{0xde, 0xad, 0xbe, 0xef, 15: 0x42}
	for _, tc := range []struct {
		name  string
		extra string
		iv    func(seq int) [16]byte
	}{
		{"explicit-iv", `#EXT-X-KEY:METHOD=AES-128,URI="key.bin",IV=0xdeadbeef000000000000000000000042` + "\n", func(int) [16]byte { return explicit }},
		{"derived-iv", `#EXT-X-KEY:METHOD=AES-128,URI="key.bin"` + "\n", func(seq int) [16]byte { return [16]byte{15: byte(seq)} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const n = 6
			files := map[string]string{"/key.bin": string(key)}
			var want []byte
			for i := range n {
				plain := bytes.Repeat([]byte{byte(0x30 + i)}, 300+i*11)
				want = append(want, plain...)
				files[fmt.Sprintf("/seg%d.ts", i)] = string(pkcs7Encrypt(t, plain, key, tc.iv(i)))
			}
			files["/index.m3u8"] = mediaPlaylist(n, "seg", ".ts", tc.extra)
			srv := newHLSServer(t, 20*time.Millisecond, files)
			out := filepath.Join(t.TempDir(), "v.ts")
			if res := run(t, srv, out, "-j", "4"); res.code != 0 {
				t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
			}
			if !bytes.Equal(readFile(t, out), want) {
				t.Fatal("decrypted output mismatch")
			}
			if srv.hit("/key.bin") != 1 {
				t.Errorf("key fetched %d times", srv.hit("/key.bin"))
			}
		})
	}
}

func TestHLSByteRange(t *testing.T) {
	file := randomData(1000)
	pl := "#EXTM3U\n#EXT-X-VERSION:4\n#EXT-X-TARGETDURATION:2\n" +
		"#EXTINF:2,\n#EXT-X-BYTERANGE:300@100\nmedia.ts\n" +
		"#EXTINF:2,\n#EXT-X-BYTERANGE:200\nmedia.ts\n" +
		"#EXTINF:2,\n#EXT-X-BYTERANGE:100@900\nmedia.ts\n#EXT-X-ENDLIST\n"
	srv := newHLSServer(t, 0, map[string]string{"/index.m3u8": pl, "/media.ts": string(file)})
	out := filepath.Join(t.TempDir(), "v.ts")
	if res := run(t, srv, out); res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	want := append(append(bytes.Clone(file[100:400]), file[400:600]...), file[900:1000]...)
	if !bytes.Equal(readFile(t, out), want) {
		t.Fatal("byte ranges were not applied (implicit offset continues from previous range)")
	}
}

func TestHLSGapSkipped(t *testing.T) {
	files, _ := segs("seg", ".ts", 3)
	files["/index.m3u8"] = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg0.ts\n#EXTINF:2,\n#EXT-X-GAP\nseg1.ts\n#EXTINF:2,\nseg2.ts\n#EXT-X-ENDLIST\n"
	srv := newHLSServer(t, 0, files)
	out := filepath.Join(t.TempDir(), "v.ts")
	if res := run(t, srv, out); res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if want := append([]byte(files["/seg0.ts"]), files["/seg2.ts"]...); !bytes.Equal(readFile(t, out), want) {
		t.Fatal("GAP segment was not skipped")
	}
	if srv.hit("/seg1.ts") != 0 {
		t.Error("GAP segment was requested")
	}
}

func TestHLSSampleAESIsUnsupported(t *testing.T) {
	files, _ := segs("seg", ".ts", 2)
	files["/index.m3u8"] = mediaPlaylist(2, "seg", ".ts", "#EXT-X-KEY:METHOD=SAMPLE-AES,URI=\"k\"\n")
	srv := newHLSServer(t, 0, files)
	out := filepath.Join(t.TempDir(), "v.ts")
	res := run(t, srv, out, "--progress", "json")
	if res.code != 4 || !strings.Contains(res.stdout, `"code":"unsupported"`) {
		t.Fatalf("code=%d stdout=%s stderr=%s", res.code, res.stdout, res.stderr)
	}
	if srv.hit("/seg") != 0 || srv.hit("/k") != 0 {
		t.Error("segments or key requested before the unsupported error")
	}
	for _, p := range []string{out, out + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists", p)
		}
	}
}

func TestHLSExtensionMismatch(t *testing.T) {
	files, _ := segs("seg", ".ts", 2)
	files["/index.m3u8"] = mediaPlaylist(2, "seg", ".ts", "")
	srv := newHLSServer(t, 0, files)
	out := filepath.Join(t.TempDir(), "v.mp4")
	res := run(t, srv, out)
	if res.code != 2 || !strings.Contains(res.stderr, "--remux") || !strings.Contains(res.stderr, ".ts") {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if srv.hit("/seg") != 0 {
		t.Error("segments fetched before the extension check")
	}
}

func TestHLSJSONEvents(t *testing.T) {
	files, want := segs("seg", ".ts", 8)
	files["/index.m3u8"] = mediaPlaylist(8, "seg", ".ts", "")
	srv := newHLSServer(t, 0, files)
	out := filepath.Join(t.TempDir(), "v.ts")
	res := run(t, srv, out, "--progress", "json")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	var evs []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(res.stdout), "\n") {
		var ev map[string]any
		if err := json.Unmarshal([]byte(l), &ev); err != nil {
			t.Fatalf("not JSON: %q", l)
		}
		evs = append(evs, ev)
	}
	first, last := evs[0], evs[len(evs)-1]
	if first["type"] != "start" || first["kind"] != "hls" || first["live"] != false ||
		first["total_segments"] != float64(8) || first["total_bytes"] != nil {
		t.Fatalf("start: %v", first)
	}
	prog := evs[len(evs)-2]
	if prog["type"] != "progress" || prog["completed_segments"] != float64(8) || prog["downloaded_bytes"] != float64(len(want)) {
		t.Fatalf("final progress: %v", prog)
	}
	if last["type"] != "done" || last["bytes"] != float64(len(want)) {
		t.Fatalf("done: %v", last)
	}
}

func TestHLSPlaylistWithBOMIsDetected(t *testing.T) {
	files, want := segs("seg", ".ts", 3)
	files["/play"] = "\xef\xbb\xbf" + mediaPlaylist(3, "seg", ".ts", "")
	ranged := newHLSServer(t, 0, files)
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, files[r.URL.Path])
	}))
	defer plain.Close()
	for name, url := range map[string]string{"ranged": ranged.URL, "without Range": plain.URL} {
		out := filepath.Join(t.TempDir(), "v.ts")
		res := grabz(t, "-o", out, url+"/play")
		if res.code != 0 || !bytes.Equal(readFile(t, out), want) {
			t.Errorf("%s: code=%d stderr=%s", name, res.code, res.stderr)
		}
	}
}

func TestHLSRealFFmpegOutputPassesFFprobe(t *testing.T) {
	ffmpeg, err1 := exec.LookPath("ffmpeg")
	ffprobe, err2 := exec.LookPath("ffprobe")
	if err1 != nil || err2 != nil {
		t.Skip("ffmpeg/ffprobe not installed")
	}
	dir := t.TempDir()
	gen := exec.CommandContext(t.Context(), ffmpeg, "-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc=duration=6:size=160x120:rate=15",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=6",
		"-c:v", "mpeg2video", "-c:a", "mp2", "-f", "hls", "-hls_time", "1", "-hls_playlist_type", "vod",
		"-hls_segment_filename", filepath.Join(dir, "seg%d.ts"), filepath.Join(dir, "index.m3u8"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Skipf("ffmpeg cannot generate fixture: %v: %s", err, out)
	}
	srv := httptest.NewServer(http.FileServer(http.Dir(dir)))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "real.ts")
	res := grabz(t, "-j", "3", "-o", out, srv.URL+"/index.m3u8")
	if res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	probe, err := exec.CommandContext(t.Context(), ffprobe, "-v", "error", "-show_entries", "stream=codec_name,codec_type", "-of", "csv=p=0", out).CombinedOutput()
	if err != nil || !strings.Contains(string(probe), "mpeg2video") || !strings.Contains(string(probe), "mp2") {
		t.Fatalf("ffprobe: %v: %s", err, probe)
	}
}

// bmp1x1 is a 58-byte 1x1 24-bit BMP, the image hosts most often put in front of a TS
// segment: a file header (size 58, pixel data at 54), a BITMAPINFOHEADER, and one white
// pixel padded to 4 bytes.
const bmp1x1 = "BM\x3a\x00\x00\x00\x00\x00\x00\x00\x36\x00\x00\x00" +
	"\x28\x00\x00\x00\x01\x00\x00\x00\x01\x00\x00\x00\x01\x00\x18\x00" +
	"\x00\x00\x00\x00\x04\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00" +
	"\x00\x00\x00\x00\x00\x00\x00\x00" +
	"\xff\xff\xff\x00"

func TestHLSDropsAnImageThatDisguisesATSSegment(t *testing.T) {
	ffmpeg, _ := ffmpegTools(t)
	dir := t.TempDir()
	genHLS(t, ffmpeg, dir, "both", 440)
	segments := readSegments(t, dir)
	files := map[string]string{"/index.m3u8": mediaPlaylist(len(segments), "seg", ".bmp", "")}
	var want []byte
	for i, s := range segments {
		files[fmt.Sprintf("/seg%d.bmp", i)] = bmp1x1 + string(s)
		want = append(want, s...)
	}
	srv := newHLSServer(t, 0, files)
	out := filepath.Join(t.TempDir(), "v.ts")
	if res := run(t, srv, out, "-j", "3"); res.code != 0 {
		t.Fatalf("code=%d stderr=%s", res.code, res.stderr)
	}
	if got := readFile(t, out); !bytes.Equal(got, want) {
		t.Fatalf("output is %d bytes starting % x, want the %d bytes of the original segments", len(got), got[:min(8, len(got))], len(want))
	}
}

func TestHLSSIGINTRemovesPartAndExits130(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("SIGINT delivery is not supported on Windows")
	}
	t.Parallel()
	segment := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/index.m3u8" {
			_, _ = w.Write([]byte(mediaPlaylist(2, "seg", ".ts", "")))
			return
		}
		select {
		case segment <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	outDir := t.TempDir()
	out := filepath.Join(outDir, "v.ts")
	cmd, wait := startGrabz(t, "-o", out, srv.URL+"/index.m3u8")
	select {
	case <-segment:
	case <-time.After(10 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("download never started")
	}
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
}
