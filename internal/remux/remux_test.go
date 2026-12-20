package remux

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"
)

func TestArgs(t *testing.T) {
	base := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	cases := []struct {
		name   string
		inputs []string
		output string
		want   []string
	}{
		{
			"one input mp4",
			[]string{"a.part"},
			"o.part.mp4",
			[]string{"-i", "file:a.part", "-c", "copy", "-movflags", "+faststart", "file:o.part.mp4"},
		},
		{"one input mkv", []string{"a.part"}, "o.part.mkv", []string{"-i", "file:a.part", "-c", "copy", "file:o.part.mkv"}},
		{"mov uppercase", []string{"a"}, "o.part.MOV", []string{"-i", "file:a", "-c", "copy", "-movflags", "+faststart", "file:o.part.MOV"}},
		{
			"leading dash and colon",
			[]string{"-clip.mp4.part"},
			"12:30.part.mp4",
			[]string{"-i", "file:-clip.mp4.part", "-c", "copy", "-movflags", "+faststart", "file:12:30.part.mp4"},
		},
		{
			"two inputs",
			[]string{"v", "a"},
			"o.part.mp4",
			[]string{"-i", "file:v", "-i", "file:a", "-map", "0:v", "-map", "1:a", "-c", "copy", "-movflags", "+faststart", "file:o.part.mp4"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got, want := Args(tc.inputs, tc.output), append(slices.Clone(base), tc.want...); !slices.Equal(got, want) {
				t.Fatalf("got %v\nwant %v", got, want)
			}
		})
	}
}

func TestPartPathKeepsExtension(t *testing.T) {
	for in, want := range map[string]string{
		"out.mp4":         "out.part.mp4",
		"/d/a.b/x.mkv":    "/d/a.b/x.part.mkv",
		"/d/a.b/x.tar.ts": "/d/a.b/x.tar.part.ts",
	} {
		if got := PartPath(in); got != want {
			t.Errorf("PartPath(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLocateMissing(t *testing.T) {
	var re *Error
	_, err := Locate(filepath.Join(t.TempDir(), "nope"))
	if !errors.As(err, &re) {
		t.Fatalf("got %v, want *Error", err)
	}
	t.Setenv("PATH", t.TempDir())
	if _, err := Locate(""); !errors.As(err, &re) {
		t.Fatalf("PATH lookup: got %v, want *Error", err)
	}
}

func TestLocateFlagWins(t *testing.T) {
	name := "myffmpeg"
	if runtime.GOOS == "windows" {
		name += ".exe" // LookPath only accepts PATHEXT extensions on Windows
	}
	fake := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(fake, []byte("#!/bin/sh\n"), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
	got, err := Locate(fake)
	if err != nil || got != fake {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestRunReplacesASymlinkAtThePartPath(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nfor last; do :; done\necho remuxed > \"${last#file:}\"\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	final := filepath.Join(dir, "o.mp4")
	if err := os.Symlink(victim, PartPath(final)); err != nil {
		t.Skipf("cannot create a symlink: %v", err)
	}
	if err := Run(t.Context(), fake, []string{"in"}, final); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "old" {
		t.Fatalf("symlink target overwritten: %q", b)
	}
	if b, _ := os.ReadFile(final); string(b) != "remuxed\n" {
		t.Fatalf("final = %q", b)
	}
}

func TestRunFailureCarriesStderrAndLeavesNoPart(t *testing.T) {
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no /bin/sh")
	}
	dir := t.TempDir()
	fake := filepath.Join(dir, "ffmpeg")
	script := "#!/bin/sh\nfor last; do :; done\n: > \"${last#file:}\"\necho boom >&2\nexit 1\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil { //nolint:gosec // test fixture must be executable
		t.Fatal(err)
	}
	final := filepath.Join(dir, "o.mp4")
	err := Run(t.Context(), fake, []string{"in"}, final)
	var re *Error
	if !errors.As(err, &re) || re.Stderr != "boom\n" {
		t.Fatalf("got %v", err)
	}
	for _, p := range []string{final, PartPath(final)} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s exists after failure", p)
		}
	}
}
