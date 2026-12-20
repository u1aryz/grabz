package app

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/u1aryz/grabz/internal/direct"
	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

func opts(url, out string) Options {
	return Options{
		URL: url, Output: out, Concurrency: 4, Retries: 0, Timeout: 2 * time.Second,
		Progress: progress.ModeNone, UserAgent: "grabz/test",
	}
}

func TestRunDirectDefaultNameFromURLAndContentType(t *testing.T) {
	data := make([]byte, 1000)
	_, _ = rand.Read(data)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/webm")
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
	}))
	defer srv.Close()
	t.Chdir(t.TempDir())
	if err := Run(context.Background(), opts(srv.URL+"/clip", ""), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile("clip.webm")
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("err=%v len=%d", err, len(got))
	}
}

// emptyPlaylist is a playlist with no segments, so HLS detection ends in a "no segments" usage error.
const emptyPlaylist = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n"

func TestDetectsPlaylistByContentTypeAndMagic(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"content type": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "Application/X-MpegURL; charset=utf-8")
			_, _ = w.Write([]byte(emptyPlaylist))
		},
		"magic, ranged": func(w http.ResponseWriter, r *http.Request) {
			http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte(emptyPlaylist)))
		},
		"magic, no range": func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(emptyPlaylist))
		},
	} {
		srv := httptest.NewServer(h)
		err := Run(context.Background(), opts(srv.URL+"/stream", filepath.Join(t.TempDir(), "o")), &bytes.Buffer{}, &bytes.Buffer{})
		srv.Close()
		var ue *UsageError
		if !errors.As(err, &ue) || !strings.Contains(ue.Msg, "no downloadable segments") {
			t.Errorf("%s: err=%v, want HLS detection (no downloadable segments)", name, err)
		}
	}
}

func TestHashStartingFileIsDirect(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, bytes.NewReader([]byte("#not a playlist")))
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "o.bin")
	if err := Run(context.Background(), opts(srv.URL+"/f", out), &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
}

func TestMuxedDefaultAudioSkipsSeparateAudioTrack(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n" +
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"English\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES\n" +
			"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"Japanese\",LANGUAGE=\"ja\",AUTOSELECT=YES,URI=\"ja.m3u8\"\n" +
			"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,AUDIO=\"aud\"\n" +
			"vid.m3u8\n"))
	})
	mux.HandleFunc("/vid.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nvid.ts\n#EXT-X-ENDLIST\n"))
	})
	mux.HandleFunc("/ja.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nja.ts\n#EXT-X-ENDLIST\n"))
	})
	mux.HandleFunc("/vid.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("VIDEO")) })
	mux.HandleFunc("/ja.ts", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("JAPANESE")) })
	srv := httptest.NewServer(mux)
	defer srv.Close()

	dir := t.TempDir()
	out := filepath.Join(dir, "clip.ts")
	o := opts(srv.URL+"/master.m3u8", out)
	o.Progress = progress.ModeJSON
	o.AudioLang = "en"
	var stdout bytes.Buffer
	if err := Run(context.Background(), o, &stdout, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "clip.audio.ts")); !os.IsNotExist(err) {
		t.Fatal("separate audio file must not be created when default audio is muxed")
	}
	if strings.Contains(stdout.String(), "\"type\":\"warning\"") {
		t.Fatalf("unexpected warning for muxed language match: %s", stdout.String())
	}

	dir2 := t.TempDir()
	out2 := filepath.Join(dir2, "clip.ts")
	o2 := opts(srv.URL+"/master.m3u8", out2)
	o2.AudioLang = "ja"
	if err := Run(context.Background(), o2, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir2, "clip.audio.ts")); err != nil || string(b) != "JAPANESE" {
		t.Fatalf("ja audio = %q, %v", b, err)
	}
}

func TestDirectSingleConnectionWithOutputSkipsProbe(t *testing.T) {
	data := []byte("single-use payload")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) > 1 {
			w.WriteHeader(http.StatusGone)
			return
		}
		_, _ = w.Write(data)
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "one.bin")
	o := opts(srv.URL+"/token", out)
	o.Type = KindDirect
	o.Concurrency = 1
	if err := Run(context.Background(), o, &bytes.Buffer{}, &bytes.Buffer{}); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(out); err != nil || !bytes.Equal(got, data) || hits.Load() != 1 {
		t.Fatalf("hits=%d got=%q err=%v", hits.Load(), got, err)
	}
}

func TestExistingOutputFailsBeforeNetwork(t *testing.T) {
	out := filepath.Join(t.TempDir(), "o.mp4")
	_ = os.WriteFile(out, []byte("x"), 0o644)
	err := Run(context.Background(), opts("http://127.0.0.1:1/v.mp4", out), &bytes.Buffer{}, &bytes.Buffer{})
	if code, _ := Classify(err); code != ExitUsage {
		t.Fatalf("err=%v code=%d", err, code)
	}

	dirOpts := opts("http://127.0.0.1:1/v.mp4", t.TempDir())
	dirOpts.Force = true
	err = Run(context.Background(), dirOpts, &bytes.Buffer{}, &bytes.Buffer{})
	if code, _ := Classify(err); code != ExitUsage {
		t.Fatalf("dir with force: err=%v code=%d", err, code)
	}

	dotOpts := opts("http://127.0.0.1:1/v.mp4", filepath.Join(t.TempDir(), "out."))
	dotOpts.Remux = true
	err = Run(context.Background(), dotOpts, &bytes.Buffer{}, &bytes.Buffer{})
	if code, _ := Classify(err); code != ExitUsage {
		t.Fatalf("trailing dot remux: err=%v code=%d", err, code)
	}
}

type cancelAtEndReporter struct {
	progress.Reporter
	target int64
	cancel context.CancelFunc
}

func (r *cancelAtEndReporter) Track(name string, totalBytes int64, totalSegments int) progress.Track {
	return &cancelAtEndTrack{Track: r.Reporter.Track(name, totalBytes, totalSegments), target: r.target, cancel: r.cancel}
}

type cancelAtEndTrack struct {
	progress.Track
	target int64
	got    int64
	cancel context.CancelFunc
}

func (tr *cancelAtEndTrack) AddBytes(n int64) {
	tr.Track.AddBytes(n)
	tr.got += n
	if tr.got >= tr.target {
		tr.cancel()
	}
}

func TestLateCancelOnKnownSizeDirectDownloadIsInterrupted(t *testing.T) {
	const body = "hello"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "5")
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "known.bin")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	o := opts(srv.URL+"/known.bin", out)
	s := &session{
		opts:   o,
		client: httpx.New(httpx.Config{Retries: 0, Timeout: o.Timeout}),
		rep:    &cancelAtEndReporter{Reporter: progress.New(progress.ModeNone, &bytes.Buffer{}, &bytes.Buffer{}), target: int64(len(body)), cancel: cancel},
		stdout: &bytes.Buffer{},
		finish: context.Background(),
	}
	err := s.downloadDirect(ctx, direct.Info{Size: int64(len(body))}, true)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	for _, p := range []string{out, out + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", p)
		}
	}
}

func TestInterruptedUnknownSizeDownloadWithNoBytesIsDeleted(t *testing.T) {
	downloading := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		if r.Header.Get("Range") == "bytes=0-0" {
			_, _ = w.Write([]byte("abc"))
			return
		}
		close(downloading)
		<-r.Context().Done()
	}))
	defer srv.Close()
	out := filepath.Join(t.TempDir(), "radio.bin")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-downloading
		cancel()
	}()
	err := Run(ctx, opts(srv.URL+"/radio", out), &bytes.Buffer{}, &bytes.Buffer{})
	if code, kind := Classify(err); code != ExitInterrupted || kind != "interrupted" {
		t.Fatalf("err=%v code=%d kind=%s", err, code, kind)
	}
	for _, p := range []string{out, out + ".part"} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", p)
		}
	}
}
