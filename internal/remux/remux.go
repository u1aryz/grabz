// Package remux merges or converts downloaded media with ffmpeg without re-encoding.
package remux

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// Error reports a missing ffmpeg or a failed ffmpeg run.
type Error struct {
	Msg string
	// Stderr is what ffmpeg printed, empty when ffmpeg did not run.
	Stderr string
	Err    error
}

func (e *Error) Error() string {
	msg := e.Msg
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	if s := strings.TrimSpace(e.Stderr); s != "" {
		msg += "\n" + s
	}
	return msg
}

func (e *Error) Unwrap() error { return e.Err }

// Locate returns the ffmpeg executable: flag (from --ffmpeg or GRABZ_FFMPEG) when set,
// else the first ffmpeg on PATH.
func Locate(flag string) (string, error) {
	name := cmpOr(flag, "ffmpeg")
	p, err := exec.LookPath(name)
	if err != nil {
		hint := "install ffmpeg or point --ffmpeg (or GRABZ_FFMPEG) at it"
		return "", &Error{Msg: fmt.Sprintf("--remux needs ffmpeg, but %q was not found; %s", name, hint), Err: err}
	}
	return p, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// faststartExts are the containers that take -movflags +faststart.
var faststartExts = []string{".mp4", ".m4v", ".m4a", ".mov"}

// PartPath returns the temp output for final: it keeps the real extension so ffmpeg
// picks the muxer, for example out.part.mp4 for out.mp4.
func PartPath(final string) string {
	ext := filepath.Ext(final)
	return strings.TrimSuffix(final, ext) + ".part" + ext
}

// Args builds the ffmpeg arguments that copy inputs into output. Two inputs are
// video first, audio second.
func Args(inputs []string, output string) []string {
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y"}
	for _, in := range inputs {
		args = append(args, "-i", in)
	}
	if len(inputs) == 2 {
		args = append(args, "-map", "0:v", "-map", "1:a")
	}
	args = append(args, "-c", "copy")
	if slices.Contains(faststartExts, strings.ToLower(filepath.Ext(output))) {
		args = append(args, "-movflags", "+faststart")
	}
	return append(args, output)
}

// Run remuxes inputs into final through PartPath(final). ffmpeg's stderr is returned
// in the error and shown nowhere else.
func Run(ctx context.Context, ffmpeg string, inputs []string, final string) error {
	part := PartPath(final)
	// ffmpeg follows a symlink at its output path; remove one so it writes a new file.
	if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
		return &Error{Msg: "cannot remove the old remux output", Err: err}
	}
	defer func() { _ = os.Remove(part) }()
	cmd := exec.CommandContext(ctx, ffmpeg, Args(inputs, part)...) //nolint:gosec // ffmpeg path is chosen by the user
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &Error{Msg: "ffmpeg failed", Stderr: stderr.String(), Err: err}
	}
	if err := os.Rename(part, final); err != nil {
		return &Error{Msg: "cannot move the remuxed file into place", Err: err}
	}
	return nil
}

// IsError reports whether err is a *Error.
func IsError(err error) bool {
	var e *Error
	return errors.As(err, &e)
}
