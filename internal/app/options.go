// Package app orchestrates detection, download and output, and maps errors to exit codes.
package app

import (
	"fmt"
	"net/http"
	"time"

	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/progress"
)

// Kind is the stream type of a URL.
type Kind int

// Stream kinds. KindAuto means detect.
const (
	KindAuto Kind = iota
	KindHLS
	KindDirect
)

func (k Kind) String() string {
	switch k {
	case KindHLS:
		return "hls"
	case KindDirect:
		return "direct"
	}
	return "auto"
}

// Options are the validated settings for one run.
type Options struct {
	URL         string
	Output      string
	Force       bool
	Concurrency int
	Type        Kind
	Referer     string
	Headers     http.Header
	UserAgent   string
	Retries     int
	Timeout     time.Duration
	Remux       bool
	FFmpeg      string
	Quality     hls.Quality
	List        bool
	AudioLang   string
	Duration    time.Duration
	Progress    progress.Mode
}

// UsageError reports invalid user input.
type UsageError struct{ Msg string }

func (e *UsageError) Error() string { return e.Msg }

// Usagef builds a UsageError.
func Usagef(format string, args ...any) error {
	return &UsageError{Msg: fmt.Sprintf(format, args...)}
}

// NotImplementedError reports a feature that is not built yet.
type NotImplementedError struct{ Feature string }

func (e *NotImplementedError) Error() string { return e.Feature + " is not implemented yet" }
