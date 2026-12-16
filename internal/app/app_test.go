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
	"testing"
	"time"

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

func TestExistingOutputFailsBeforeNetwork(t *testing.T) {
	out := filepath.Join(t.TempDir(), "o.mp4")
	_ = os.WriteFile(out, []byte("x"), 0o644)
	err := Run(context.Background(), opts("http://127.0.0.1:1/v.mp4", out), &bytes.Buffer{}, &bytes.Buffer{})
	if code, _ := Classify(err); code != ExitUsage {
		t.Fatalf("err=%v code=%d", err, code)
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
