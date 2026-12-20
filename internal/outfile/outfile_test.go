package outfile

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestExistingFileNeedsForce(t *testing.T) {
	p := filepath.Join(t.TempDir(), "a.mp4")
	if err := os.WriteFile(p, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	var ee *ExistsError
	if _, err := New(p, false); !errors.As(err, &ee) {
		t.Fatalf("err=%v", err)
	}
	if _, err := New(p, true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	for _, force := range []bool{false, true} {
		var de *DirError
		if _, err := New(dir, force); !errors.As(err, &de) {
			t.Fatalf("force=%v: err=%v, want *DirError", force, err)
		}
	}
}

func TestCommitReplacesAndCreatesParents(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x", "y", "a.bin")
	tg, err := New(p, false)
	if err != nil {
		t.Fatal(err)
	}
	f, err := tg.Create()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("data")
	_ = f.Close()
	if tg.Part != p+".part" {
		t.Fatalf("part=%s", tg.Part)
	}
	if err := tg.Commit(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(p); string(b) != "data" {
		t.Fatalf("content=%q", b)
	}
	if _, err := os.Stat(tg.Part); !os.IsNotExist(err) {
		t.Fatal("part file left behind")
	}
}

func TestCreateReplacesASymlinkInsteadOfFollowingIt(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	tg, _ := New(filepath.Join(dir, "a.mp4"), false)
	if err := os.Symlink(victim, tg.Part); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	f, err := tg.Create()
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("new")
	_ = f.Close()
	if b, _ := os.ReadFile(victim); string(b) != "old" {
		t.Fatalf("symlink target overwritten: %q", b)
	}
	if fi, err := os.Lstat(tg.Part); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("part is not a regular file: %v %v", fi, err)
	}
}

func TestCleanupRemovesPart(t *testing.T) {
	tg, _ := New(filepath.Join(t.TempDir(), "a"), false)
	f, _ := tg.Create()
	_ = f.Close()
	tg.Cleanup()
	if _, err := os.Stat(tg.Part); !os.IsNotExist(err) {
		t.Fatal("part file still present")
	}
}

func TestDefaultStem(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for url, want := range map[string]string{
		"https://h/a/video.mp4":         "video",
		"https://h/a/index.m3u8?x=1":    "index",
		"https://h/a/noext":             "noext",
		"https://h/":                    "grabz-20260102-030405",
		"https://h":                     "grabz-20260102-030405",
		"https://h/a/..":                "grabz-20260102-030405",
		"https://h/a/clip.final.tar.gz": "clip.final.tar",
		"https://h/a/b%01c.mp4":         "grabz-20260102-030405",
		"https://h/a/b%7Fc.mp4":         "grabz-20260102-030405",
		"https://h/a/b%0Ac.mp4":         "grabz-20260102-030405",
		"https://h/a/a%3Cb.mp4":         "grabz-20260102-030405",
		"https://h/a/a%3Eb.mp4":         "grabz-20260102-030405",
		"https://h/a/a%22b.mp4":         "grabz-20260102-030405",
		"https://h/a/a%7Cb.mp4":         "grabz-20260102-030405",
		"https://h/a/a%3Fb.mp4":         "grabz-20260102-030405",
		"https://h/a/a*b.mp4":           "grabz-20260102-030405",
		"https://h/a/CON.mp4":           "grabz-20260102-030405",
		"https://h/a/nul":               "grabz-20260102-030405",
		"https://h/a/Com1.tar.gz":       "grabz-20260102-030405",
		"https://h/a/lpt9.ts":           "grabz-20260102-030405",
		"https://h/a/CON%20.mp4":        "grabz-20260102-030405",
		"https://h/a/COM1%20%20.ts":     "grabz-20260102-030405",
		"https://h/a/NUL%20.tar.gz":     "grabz-20260102-030405",
		"https://h/a/trailing%20":       "grabz-20260102-030405",
		"https://h/a/....":              "grabz-20260102-030405",
		"https://h/a/console.mp4":       "console",
		"https://h/a/com10.mp4":         "com10",
	} {
		if got := DefaultStem(url, now); got != want {
			t.Errorf("%s: got %q want %q", url, got, want)
		}
	}
}

func TestDirectExt(t *testing.T) {
	for _, c := range []struct{ url, ct, want string }{
		{"https://h/a.mkv", "video/mp4", ".mkv"},
		{"https://h/a", "video/mp4; charset=x", ".mp4"},
		{"https://h/a.mp4%3Ftoken=1", "video/mp4", ".mp4"},
		{"https://h/a.%5Csub%5Cevil", "", ""},
		{"https://h/a.mp4%0A", "video/mp4", ".mp4"},
		{"https://h/a.mp4%20", "video/mp4", ".mp4"},
		{"https://h/a.", "video/mp4", ".mp4"},
		{"https://h/a", "application/octet-stream", ""},
		{"https://h/a", "", ""},
	} {
		if got := DirectExt(c.url, c.ct); got != c.want {
			t.Errorf("%+v: got %q", c, got)
		}
	}
}
