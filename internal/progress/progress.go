// Package progress reports download progress as a bar, NDJSON events, or nothing.
package progress

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"

	"golang.org/x/term"
)

// Unknown marks an unknown byte or segment total.
const Unknown = -1

// Mode selects a Reporter implementation.
type Mode int

// Progress modes. ModeAuto resolves to ModeBar on a TTY and ModeNone otherwise.
const (
	ModeAuto Mode = iota
	ModeBar
	ModeJSON
	ModeNone
)

// ParseMode parses the --progress flag value.
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(s) {
	case "auto":
		return ModeAuto, nil
	case "bar":
		return ModeBar, nil
	case "json":
		return ModeJSON, nil
	case "none":
		return ModeNone, nil
	}
	return 0, fmt.Errorf("invalid progress mode %q (want auto, bar, json or none)", s)
}

// Start describes a download for the start event.
type Start struct {
	URL           string
	Kind          string
	Live          bool
	Outputs       []string
	TotalBytes    int64 // Unknown if not known
	TotalSegments int   // Unknown if not known
}

// Reporter receives the lifecycle of one download. Methods are safe for concurrent use.
type Reporter interface {
	Start(Start)
	// Track adds a download track (for example video or audio) and returns its counters.
	Track(name string, totalBytes int64, totalSegments int) Track
	Warn(msg string)
	RemuxStart()
	RemuxDone()
	Done(outputs []string)
	Fail(code, msg string)
	// Close releases resources. It is safe to call more than once.
	Close()
}

// Track counts the progress of one track.
type Track interface {
	// AddBytes adds n downloaded bytes. n is negative when a failed attempt is rolled back.
	AddBytes(n int64)
	SegmentDone()
	Finish()
}

// New returns the Reporter for mode. ModeAuto picks the bar only when stderr is a terminal.
func New(mode Mode, stdout, stderr io.Writer) Reporter {
	if mode == ModeAuto {
		mode = ModeNone
		if f, ok := underlying(stderr).(*os.File); ok && term.IsTerminal(int(f.Fd())) { //nolint:gosec // fd fits in int
			mode = ModeBar
		}
	}
	switch mode {
	case ModeBar:
		return newBar(stderr)
	case ModeJSON:
		return newJSON(stdout)
	default:
		return none{}
	}
}

type none struct{}

func (none) Start(Start)                    {}
func (none) Track(string, int64, int) Track { return noTrack{} }
func (none) Warn(msg string)                { slog.Warn(msg) }
func (none) RemuxStart()                    {}
func (none) RemuxDone()                     {}
func (none) Done([]string)                  {}
func (none) Fail(string, string)            {}
func (none) Close()                         {}

type noTrack struct{}

func (noTrack) AddBytes(int64) {}
func (noTrack) SegmentDone()   {}
func (noTrack) Finish()        {}
