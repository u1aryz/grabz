package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestParseSemver(t *testing.T) {
	tests := []struct {
		tag  string
		want semver
		ok   bool
	}{
		{tag: "v0.0.0", want: semver{0, 0, 0}, ok: true},
		{tag: "v0.4.3", want: semver{0, 4, 3}, ok: true},
		{tag: "v1.12.34", want: semver{1, 12, 34}, ok: true},
		{tag: "0.4.3", ok: false},
		{tag: "v1.2", ok: false},
		{tag: "v1.2.3.4", ok: false},
		{tag: "v1.2.3-rc.1", ok: false},
		{tag: "v01.2.3", ok: false},
		{tag: "v1.02.3", ok: false},
		{tag: "v1.-2.3", ok: false},
		{tag: "", ok: false},
	}

	for _, tc := range tests {
		got, ok := parseSemver(tc.tag)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseSemver(%q) = (%v, %v), want (%v, %v)", tc.tag, got, ok, tc.want, tc.ok)
		}
	}
}

func TestLatestSemver(t *testing.T) {
	tests := []struct {
		name  string
		tags  []string
		want  semver
		found bool
	}{
		{
			name:  "empty",
			tags:  nil,
			want:  semver{0, 0, 0},
			found: false,
		},
		{
			name:  "only non-semver tags",
			tags:  []string{"latest", "v1.0.0-alpha.1", "release-1"},
			want:  semver{0, 0, 0},
			found: false,
		},
		{
			name:  "numeric comparison over lexical",
			tags:  []string{"v0.9.0", "v0.10.0", "v0.4.3", "v0.10.2"},
			want:  semver{0, 10, 2},
			found: true,
		},
		{
			name:  "ignores prerelease and picks highest stable",
			tags:  []string{"v1.0.0", "v2.0.0-rc.1", "v1.2.0"},
			want:  semver{1, 2, 0},
			found: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, found := latestSemver(tc.tags)
			if found != tc.found || got != tc.want {
				t.Errorf("latestSemver(%v) = (%v, %v), want (%v, %v)", tc.tags, got, found, tc.want, tc.found)
			}
		})
	}
}

func TestBump(t *testing.T) {
	tests := []struct {
		current semver
		kind    bumpKind
		want    semver
	}{
		{semver{0, 0, 0}, bumpPatch, semver{0, 0, 1}},
		{semver{0, 0, 0}, bumpMinor, semver{0, 1, 0}},
		{semver{0, 0, 0}, bumpMajor, semver{1, 0, 0}},
		{semver{0, 4, 3}, bumpPatch, semver{0, 4, 4}},
		{semver{0, 4, 3}, bumpMinor, semver{0, 5, 0}},
		{semver{0, 4, 3}, bumpMajor, semver{1, 0, 0}},
		{semver{1, 2, 9}, bumpMinor, semver{1, 3, 0}},
		{semver{1, 2, 9}, bumpMajor, semver{2, 0, 0}},
	}

	for _, tc := range tests {
		got := tc.current.bump(tc.kind)
		if got != tc.want {
			t.Errorf("%v.bump(%v) = %v, want %v", tc.current, tc.kind, got, tc.want)
		}
	}
}

func TestSelectBumpInteractive(t *testing.T) {
	current := semver{0, 4, 3}
	options := bumpOptions(current)

	tests := []struct {
		name    string
		input   string
		want    bumpKind
		wantErr error
	}{
		{name: "default enter selects patch", input: "\r", want: bumpPatch},
		{name: "down arrow selects minor", input: "\x1b[B\r", want: bumpMinor},
		{name: "two down arrows select major", input: "\x1b[B\x1b[B\r", want: bumpMajor},
		{name: "up arrow wraps to major", input: "\x1b[A\r", want: bumpMajor},
		{name: "vim j and k", input: "jjk\r", want: bumpMinor},
		{name: "number shortcut 3", input: "3\r", want: bumpMajor},
		{name: "q cancels", input: "q", wantErr: errCanceled},
		{name: "ctrl+c cancels", input: "\x03", wantErr: errCanceled},
		{name: "standalone esc cancels", input: "\x1b", wantErr: errCanceled},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			restored := false
			tio := termIO{
				in:      strings.NewReader(tc.input),
				out:     &out,
				errOut:  &out,
				isTTY:   func() bool { return true },
				makeRaw: func() (func(), error) { return func() { restored = true }, nil },
			}

			got, err := selectBump(tio, bufio.NewReader(tio.in), current, options)
			if !restored {
				t.Error("terminal raw mode was not restored")
			}
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("selectBump() error = %v, want %v", err, tc.wantErr)
			}
			if tc.wantErr == nil && got.Kind != tc.want {
				t.Errorf("selectBump() kind = %v, want %v", got.Kind, tc.want)
			}
		})
	}
}

func TestConfirmInteractive(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    bool
		wantErr error
	}{
		{name: "lowercase y", input: "y", want: true},
		{name: "uppercase Y", input: "Y", want: true},
		{name: "lowercase n", input: "n", want: false},
		{name: "enter defaults to no", input: "\r", want: false},
		{name: "ctrl+c cancels", input: "\x03", wantErr: errCanceled},
		{name: "ignores other keys before y", input: "xy", want: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var out bytes.Buffer
			tio := termIO{
				in:      strings.NewReader(tc.input),
				out:     &out,
				errOut:  &out,
				isTTY:   func() bool { return true },
				makeRaw: func() (func(), error) { return func() {}, nil },
			}

			got, err := confirm(tio, bufio.NewReader(tio.in), "Proceed?")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("confirm() error = %v, want %v", err, tc.wantErr)
			}
			if got != tc.want {
				t.Errorf("confirm() = %v, want %v", got, tc.want)
			}
		})
	}
}

type fakeGit struct {
	status       string
	branch       string
	tags         []string
	existingTags map[string]bool
	createErr    error
	pushErr      error

	createdTag string
	createdMsg string
	pushedRem  string
	pushedTag  string
}

func (f *fakeGit) StatusPorcelain(context.Context) (string, error) { return f.status, nil }
func (f *fakeGit) CurrentBranch(context.Context) (string, error)   { return f.branch, nil }
func (f *fakeGit) Tags(context.Context) ([]string, error)          { return f.tags, nil }
func (f *fakeGit) TagExists(_ context.Context, tag string) (bool, error) {
	return f.existingTags[tag], nil
}

func (f *fakeGit) CreateTag(_ context.Context, tag, message string) error {
	if f.createErr != nil {
		return f.createErr
	}
	f.createdTag = tag
	f.createdMsg = message
	return nil
}

func (f *fakeGit) PushTag(_ context.Context, remote, tag string) error {
	if f.pushErr != nil {
		return f.pushErr
	}
	f.pushedRem = remote
	f.pushedTag = tag
	return nil
}

func TestRun(t *testing.T) {
	t.Run("happy path interactive minor bump", func(t *testing.T) {
		git := &fakeGit{
			branch: "main",
			tags:   []string{"v0.4.2", "v0.4.3"},
		}
		var out bytes.Buffer
		tio := termIO{
			in:      strings.NewReader("\x1b[B\ry"),
			out:     &out,
			errOut:  &out,
			isTTY:   func() bool { return true },
			makeRaw: func() (func(), error) { return func() {}, nil },
		}

		if err := run(context.Background(), git, tio, config{remote: "origin"}); err != nil {
			t.Fatalf("run() unexpected error: %v", err)
		}
		if git.createdTag != "v0.5.0" || git.createdMsg != "Release v0.5.0" {
			t.Errorf("CreateTag got (%q, %q), want (v0.5.0, Release v0.5.0)", git.createdTag, git.createdMsg)
		}
		if git.pushedRem != "origin" || git.pushedTag != "v0.5.0" {
			t.Errorf("PushTag got (%q, %q), want (origin, v0.5.0)", git.pushedRem, git.pushedTag)
		}
	})

	t.Run("dirty working tree fails", func(t *testing.T) {
		git := &fakeGit{
			status: " M mise.toml\n",
			branch: "main",
		}
		var out bytes.Buffer
		tio := termIO{in: strings.NewReader(""), out: &out, errOut: &out}

		err := run(context.Background(), git, tio, config{remote: "origin"})
		if err == nil || !strings.Contains(err.Error(), "working tree is not clean") {
			t.Fatalf("run() error = %v, want dirty working tree error", err)
		}
	})

	t.Run("declining confirmation cancels without tagging", func(t *testing.T) {
		git := &fakeGit{
			branch: "main",
			tags:   []string{"v0.4.3"},
		}
		var out bytes.Buffer
		tio := termIO{
			in:      strings.NewReader("\rn"),
			out:     &out,
			errOut:  &out,
			isTTY:   func() bool { return true },
			makeRaw: func() (func(), error) { return func() {}, nil },
		}

		err := run(context.Background(), git, tio, config{remote: "origin"})
		if !errors.Is(err, errCanceled) {
			t.Fatalf("run() error = %v, want errCanceled", err)
		}
		if git.createdTag != "" || git.pushedTag != "" {
			t.Errorf("expected no git writes, got tag=%q push=%q", git.createdTag, git.pushedTag)
		}
	})

	t.Run("dry run prints commands without tagging", func(t *testing.T) {
		git := &fakeGit{
			branch: "main",
			tags:   []string{"v0.4.3"},
		}
		var out bytes.Buffer
		tio := termIO{
			in:      strings.NewReader("\ry"),
			out:     &out,
			errOut:  &out,
			isTTY:   func() bool { return true },
			makeRaw: func() (func(), error) { return func() {}, nil },
		}

		err := run(context.Background(), git, tio, config{dryRun: true, remote: "origin"})
		if err != nil {
			t.Fatalf("run() unexpected error: %v", err)
		}
		if git.createdTag != "" || git.pushedTag != "" {
			t.Errorf("dry-run should not mutate git, got tag=%q push=%q", git.createdTag, git.pushedTag)
		}
		if !strings.Contains(out.String(), "git tag -a v0.4.4") || !strings.Contains(out.String(), "git push origin v0.4.4") {
			t.Errorf("dry-run output missing expected commands:\n%s", out.String())
		}
	})

	t.Run("existing tag fails", func(t *testing.T) {
		git := &fakeGit{
			branch:       "main",
			tags:         []string{"v0.4.3"},
			existingTags: map[string]bool{"v0.4.4": true},
		}
		var out bytes.Buffer
		tio := termIO{
			in:      strings.NewReader("\r"),
			out:     &out,
			errOut:  &out,
			isTTY:   func() bool { return true },
			makeRaw: func() (func(), error) { return func() {}, nil },
		}

		err := run(context.Background(), git, tio, config{remote: "origin"})
		if err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("run() error = %v, want already exists error", err)
		}
	})

	t.Run("push failure reports cleanup hint", func(t *testing.T) {
		git := &fakeGit{
			branch:  "main",
			tags:    []string{"v0.4.3"},
			pushErr: errors.New("network down"),
		}
		var out bytes.Buffer
		tio := termIO{
			in:      strings.NewReader("\ry"),
			out:     &out,
			errOut:  &out,
			isTTY:   func() bool { return true },
			makeRaw: func() (func(), error) { return func() {}, nil },
		}

		err := run(context.Background(), git, tio, config{remote: "origin"})
		if err == nil || !strings.Contains(err.Error(), "git tag -d v0.4.4") {
			t.Fatalf("run() error = %v, want cleanup hint", err)
		}
	})

	t.Run("line fallback works when not a TTY", func(t *testing.T) {
		git := &fakeGit{
			branch: "feature/test",
			tags:   nil,
		}
		var out bytes.Buffer
		tio := termIO{
			in:     strings.NewReader("3\ny\n"),
			out:    &out,
			errOut: &out,
		}

		err := run(context.Background(), git, tio, config{remote: "origin"})
		if err != nil {
			t.Fatalf("run() unexpected error: %v", err)
		}
		if git.createdTag != "v1.0.0" || git.pushedTag != "v1.0.0" {
			t.Errorf("got tag=%q push=%q, want v1.0.0", git.createdTag, git.pushedTag)
		}
		if !strings.Contains(out.String(), "warning: not on main") {
			t.Errorf("expected non-main warning in output:\n%s", out.String())
		}
	})
}
