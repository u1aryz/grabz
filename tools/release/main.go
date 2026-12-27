// Command release interactively selects a semantic version bump, creates an
// annotated git tag, and pushes it to origin.
package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/term"
)

const (
	ansiReset      = "\x1b[0m"
	ansiBold       = "\x1b[1m"
	ansiDim        = "\x1b[2m"
	ansiGreen      = "\x1b[32m"
	ansiYellow     = "\x1b[33m"
	ansiCyan       = "\x1b[36m"
	ansiHideCursor = "\x1b[?25l"
	ansiShowCursor = "\x1b[?25h"
	ansiEraseDown  = "\x1b[J"
)

var errCanceled = errors.New("canceled")

type semver struct {
	Major int
	Minor int
	Patch int
}

func (v semver) String() string {
	return fmt.Sprintf("v%d.%d.%d", v.Major, v.Minor, v.Patch)
}

func (v semver) less(other semver) bool {
	if v.Major != other.Major {
		return v.Major < other.Major
	}
	if v.Minor != other.Minor {
		return v.Minor < other.Minor
	}
	return v.Patch < other.Patch
}

type bumpKind int

const (
	bumpPatch bumpKind = iota
	bumpMinor
	bumpMajor
)

func (k bumpKind) String() string {
	switch k {
	case bumpPatch:
		return "patch"
	case bumpMinor:
		return "minor"
	case bumpMajor:
		return "major"
	default:
		return "unknown"
	}
}

func (v semver) bump(kind bumpKind) semver {
	switch kind {
	case bumpPatch:
		return semver{Major: v.Major, Minor: v.Minor, Patch: v.Patch + 1}
	case bumpMinor:
		return semver{Major: v.Major, Minor: v.Minor + 1, Patch: 0}
	case bumpMajor:
		return semver{Major: v.Major + 1, Minor: 0, Patch: 0}
	default:
		return v
	}
}

func parseSemver(tag string) (semver, bool) {
	if !strings.HasPrefix(tag, "v") {
		return semver{}, false
	}
	parts := strings.Split(tag[1:], ".")
	if len(parts) != 3 {
		return semver{}, false
	}
	var nums [3]int
	for i, part := range parts {
		if part == "" || (len(part) > 1 && part[0] == '0') {
			return semver{}, false
		}
		for j := range len(part) {
			if part[j] < '0' || part[j] > '9' {
				return semver{}, false
			}
		}
		n, err := strconv.Atoi(part)
		if err != nil {
			return semver{}, false
		}
		nums[i] = n
	}
	return semver{Major: nums[0], Minor: nums[1], Patch: nums[2]}, true
}

func latestSemver(tags []string) (semver, bool) {
	var best semver
	found := false
	for _, raw := range tags {
		v, ok := parseSemver(strings.TrimSpace(raw))
		if !ok {
			continue
		}
		if !found || best.less(v) {
			best = v
			found = true
		}
	}
	return best, found
}

type bumpOption struct {
	Kind bumpKind
	Next semver
}

func bumpOptions(current semver) []bumpOption {
	return []bumpOption{
		{Kind: bumpPatch, Next: current.bump(bumpPatch)},
		{Kind: bumpMinor, Next: current.bump(bumpMinor)},
		{Kind: bumpMajor, Next: current.bump(bumpMajor)},
	}
}

type gitClient interface {
	StatusPorcelain(ctx context.Context) (string, error)
	CurrentBranch(ctx context.Context) (string, error)
	Tags(ctx context.Context) ([]string, error)
	TagExists(ctx context.Context, tag string) (bool, error)
	CreateTag(ctx context.Context, tag, message string) error
	PushTag(ctx context.Context, remote, tag string) error
}

type execGit struct{}

func (execGit) output(ctx context.Context, args ...string) (string, error) {
	// #nosec G204 -- arguments are fixed git subcommands and validated semver tags.
	cmd := exec.CommandContext(ctx, "git", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return "", fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.String(), nil
}

func (g execGit) StatusPorcelain(ctx context.Context) (string, error) {
	return g.output(ctx, "status", "--porcelain")
}

func (g execGit) CurrentBranch(ctx context.Context) (string, error) {
	out, err := g.output(ctx, "rev-parse", "--abbrev-ref", "HEAD")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(out), nil
}

func (g execGit) Tags(ctx context.Context) ([]string, error) {
	out, err := g.output(ctx, "tag", "--list")
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(out) == "" {
		return nil, nil
	}
	return strings.Split(strings.TrimRight(out, "\n"), "\n"), nil
}

func (g execGit) TagExists(ctx context.Context, tag string) (bool, error) {
	// #nosec G204 -- tag is a formatted semver string.
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "-q", "--verify", "refs/tags/"+tag)
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 1 {
		return false, nil
	}
	return false, fmt.Errorf("git rev-parse refs/tags/%s: %w", tag, err)
}

func (g execGit) CreateTag(ctx context.Context, tag, message string) error {
	_, err := g.output(ctx, "tag", "-a", tag, "-m", message)
	return err
}

func (g execGit) PushTag(ctx context.Context, remote, tag string) error {
	_, err := g.output(ctx, "push", remote, tag)
	return err
}

type termIO struct {
	in      io.Reader
	out     io.Writer
	errOut  io.Writer
	isTTY   func() bool
	makeRaw func() (restore func(), err error)
}

func defaultTermIO() termIO {
	return termIO{
		in:     os.Stdin,
		out:    os.Stdout,
		errOut: os.Stderr,
		isTTY: func() bool {
			return term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))
		},
		makeRaw: func() (func(), error) {
			fd := int(os.Stdin.Fd())
			oldState, err := term.MakeRaw(fd)
			if err != nil {
				return nil, err
			}
			return func() {
				_ = term.Restore(fd, oldState)
			}, nil
		},
	}
}

type keyEvent int

const (
	keyNone keyEvent = iota
	keyUp
	keyDown
	keyEnter
	keyCancel
	keyDigit1
	keyDigit2
	keyDigit3
)

func readKey(br *bufio.Reader) (keyEvent, error) {
	b, err := br.ReadByte()
	if err != nil {
		if errors.Is(err, io.EOF) {
			return keyCancel, nil
		}
		return keyNone, err
	}
	switch b {
	case 3, 4, 'q', 'Q': // Ctrl+C, Ctrl+D, q
		return keyCancel, nil
	case '\r', '\n':
		return keyEnter, nil
	case 'k', 'K':
		return keyUp, nil
	case 'j', 'J':
		return keyDown, nil
	case '1':
		return keyDigit1, nil
	case '2':
		return keyDigit2, nil
	case '3':
		return keyDigit3, nil
	case 0x1b:
		if br.Buffered() == 0 {
			return keyCancel, nil
		}
		next, err := br.Peek(1)
		if err != nil || (next[0] != '[' && next[0] != 'O') {
			return keyCancel, nil
		}
		_, _ = br.ReadByte()
		dir, err := br.ReadByte()
		if err != nil {
			return keyCancel, nil
		}
		switch dir {
		case 'A':
			return keyUp, nil
		case 'B':
			return keyDown, nil
		default:
			return keyNone, nil
		}
	default:
		return keyNone, nil
	}
}

func selectBump(tio termIO, br *bufio.Reader, current semver, options []bumpOption) (bumpOption, error) {
	if tio.isTTY != nil && tio.isTTY() && tio.makeRaw != nil {
		return selectBumpInteractive(tio, br, current, options)
	}
	return selectBumpLine(tio, br, current, options)
}

func selectBumpInteractive(tio termIO, br *bufio.Reader, current semver, options []bumpOption) (bumpOption, error) {
	restore, err := tio.makeRaw()
	if err != nil {
		return selectBumpLine(tio, br, current, options)
	}
	defer func() {
		_, _ = fmt.Fprint(tio.out, ansiShowCursor)
		restore()
	}()

	_, _ = fmt.Fprint(tio.out, ansiHideCursor)
	selected := 0
	linesRendered := 0

	render := func(final bool, canceled bool) {
		if linesRendered > 0 {
			_, _ = fmt.Fprintf(tio.out, "\r\x1b[%dA%s", linesRendered, ansiEraseDown)
		}
		if final {
			if canceled {
				_, _ = fmt.Fprintf(tio.out, "%s✖%s Select version bump: canceled\r\n", ansiYellow, ansiReset)
			} else {
				opt := options[selected]
				_, _ = fmt.Fprintf(
					tio.out,
					"%s✓%s Version bump: %s%s%s (%s → %s%s%s)\r\n",
					ansiGreen, ansiReset,
					ansiBold, opt.Kind, ansiReset,
					current,
					ansiCyan, opt.Next, ansiReset,
				)
			}
			linesRendered = 1
			return
		}

		_, _ = fmt.Fprintf(
			tio.out,
			"%s?%s Select version bump %s(↑/↓ or j/k, Enter to select, Esc/q to cancel)%s\r\n",
			ansiCyan, ansiReset, ansiDim, ansiReset,
		)
		for i, opt := range options {
			if i == selected {
				_, _ = fmt.Fprintf(
					tio.out,
					"  %s❯ %-5s%s  %s → %s%s%s\r\n",
					ansiCyan+ansiBold, opt.Kind, ansiReset,
					current,
					ansiBold, opt.Next, ansiReset,
				)
			} else {
				_, _ = fmt.Fprintf(
					tio.out,
					"    %-5s  %s%s → %s%s\r\n",
					opt.Kind,
					ansiDim, current, opt.Next, ansiReset,
				)
			}
		}
		linesRendered = len(options) + 1
	}

	render(false, false)
	for {
		key, err := readKey(br)
		if err != nil {
			render(true, true)
			return bumpOption{}, err
		}
		switch key {
		case keyUp:
			selected = (selected - 1 + len(options)) % len(options)
			render(false, false)
		case keyDown:
			selected = (selected + 1) % len(options)
			render(false, false)
		case keyDigit1:
			if len(options) >= 1 {
				selected = 0
				render(false, false)
			}
		case keyDigit2:
			if len(options) >= 2 {
				selected = 1
				render(false, false)
			}
		case keyDigit3:
			if len(options) >= 3 {
				selected = 2
				render(false, false)
			}
		case keyEnter:
			render(true, false)
			return options[selected], nil
		case keyCancel:
			render(true, true)
			return bumpOption{}, errCanceled
		}
	}
}

func selectBumpLine(tio termIO, br *bufio.Reader, current semver, options []bumpOption) (bumpOption, error) {
	_, _ = fmt.Fprintln(tio.out, "Select version bump:")
	for i, opt := range options {
		_, _ = fmt.Fprintf(tio.out, "  %d) %-5s  %s -> %s\n", i+1, opt.Kind, current, opt.Next)
	}
	_, _ = fmt.Fprintf(tio.out, "Choice [1-%d] (q to cancel): ", len(options))

	line, err := br.ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		if errors.Is(err, io.EOF) {
			return bumpOption{}, errCanceled
		}
		return bumpOption{}, err
	}
	choice := strings.ToLower(strings.TrimSpace(line))
	switch choice {
	case "", "q", "quit", "cancel":
		return bumpOption{}, errCanceled
	case "1", "patch":
		return options[0], nil
	case "2", "minor":
		return options[1], nil
	case "3", "major":
		return options[2], nil
	default:
		return bumpOption{}, fmt.Errorf("invalid selection %q", choice)
	}
}

func confirm(tio termIO, br *bufio.Reader, prompt string) (bool, error) {
	if tio.isTTY != nil && tio.isTTY() && tio.makeRaw != nil {
		return confirmInteractive(tio, br, prompt)
	}
	return confirmLine(tio, br, prompt)
}

func confirmInteractive(tio termIO, br *bufio.Reader, prompt string) (bool, error) {
	restore, err := tio.makeRaw()
	if err != nil {
		return confirmLine(tio, br, prompt)
	}
	defer restore()

	_, _ = fmt.Fprintf(tio.out, "%s?%s %s [y/N]: ", ansiCyan, ansiReset, prompt)
	for {
		b, err := br.ReadByte()
		if err != nil {
			_, _ = fmt.Fprint(tio.out, "\r\n")
			return false, errCanceled
		}
		switch b {
		case 'y', 'Y':
			_, _ = fmt.Fprint(tio.out, "y\r\n")
			return true, nil
		case 'n', 'N', '\r', '\n':
			_, _ = fmt.Fprint(tio.out, "n\r\n")
			return false, nil
		case 3, 4, 0x1b:
			_, _ = fmt.Fprint(tio.out, "\r\n")
			return false, errCanceled
		}
	}
}

func confirmLine(tio termIO, br *bufio.Reader, prompt string) (bool, error) {
	_, _ = fmt.Fprintf(tio.out, "%s [y/N]: ", prompt)
	line, err := br.ReadString('\n')
	if err != nil && (!errors.Is(err, io.EOF) || line == "") {
		if errors.Is(err, io.EOF) {
			return false, errCanceled
		}
		return false, err
	}
	ans := strings.ToLower(strings.TrimSpace(line))
	return ans == "y" || ans == "yes", nil
}

type config struct {
	dryRun bool
	remote string
}

func run(ctx context.Context, git gitClient, tio termIO, cfg config) error {
	status, err := git.StatusPorcelain(ctx)
	if err != nil {
		return err
	}
	if strings.TrimSpace(status) != "" {
		return errors.New("working tree is not clean; commit or stash changes before releasing")
	}

	branch, err := git.CurrentBranch(ctx)
	if err != nil {
		return err
	}

	tags, err := git.Tags(ctx)
	if err != nil {
		return err
	}
	current, hasTag := latestSemver(tags)

	_, _ = fmt.Fprintln(tio.out, "release")
	if branch != "main" {
		_, _ = fmt.Fprintf(tio.out, "  Branch:  %s %s(warning: not on main)%s\n", branch, ansiYellow, ansiReset)
	} else {
		_, _ = fmt.Fprintf(tio.out, "  Branch:  %s\n", branch)
	}
	if hasTag {
		_, _ = fmt.Fprintf(tio.out, "  Current: %s\n\n", current)
	} else {
		_, _ = fmt.Fprintf(tio.out, "  Current: %s (no semver tags yet)\n\n", current)
	}

	br := bufio.NewReader(tio.in)
	options := bumpOptions(current)
	chosen, err := selectBump(tio, br, current, options)
	if err != nil {
		return err
	}

	nextTag := chosen.Next.String()
	exists, err := git.TagExists(ctx, nextTag)
	if err != nil {
		return err
	}
	if exists {
		return fmt.Errorf("tag %s already exists", nextTag)
	}

	prompt := fmt.Sprintf("Create and push tag %s to %s?", nextTag, cfg.remote)
	if cfg.dryRun {
		prompt = fmt.Sprintf("[dry-run] Create and push tag %s to %s?", nextTag, cfg.remote)
	}
	ok, err := confirm(tio, br, prompt)
	if err != nil {
		return err
	}
	if !ok {
		return errCanceled
	}

	message := "Release " + nextTag
	if cfg.dryRun {
		_, _ = fmt.Fprintf(tio.out, "Dry run: would execute:\n  git tag -a %s -m %q\n  git push %s %s\n", nextTag, message, cfg.remote, nextTag)
		return nil
	}

	if err := git.CreateTag(ctx, nextTag, message); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(tio.out, "Created tag %s\n", nextTag)

	if err := git.PushTag(ctx, cfg.remote, nextTag); err != nil {
		return fmt.Errorf("failed to push %s (local tag was created; remove with `git tag -d %s` if needed): %w", nextTag, nextTag, err)
	}
	_, _ = fmt.Fprintf(tio.out, "Pushed %s to %s\n", nextTag, cfg.remote)
	return nil
}

func main() {
	var cfg config
	flag.BoolVar(&cfg.dryRun, "dry-run", false, "show git commands without creating or pushing a tag")
	flag.StringVar(&cfg.remote, "remote", "origin", "git remote to push the tag to")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	tio := defaultTermIO()
	err := run(ctx, execGit{}, tio, cfg)
	if err != nil {
		if errors.Is(err, errCanceled) {
			_, _ = fmt.Fprintln(tio.out, "Canceled.")
			os.Exit(0)
		}
		_, _ = fmt.Fprintf(tio.errOut, "release: %v\n", err)
		os.Exit(1)
	}
}
