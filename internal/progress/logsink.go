package progress

import (
	"io"
	"sync"
)

// LogSink is the writer behind slog. While a bar is shown the bar redirects it into
// mpb so log lines print above the bars instead of corrupting them.
type LogSink struct {
	mu     sync.Mutex
	base   io.Writer
	target io.Writer
}

// NewLogSink returns a LogSink that writes to w until redirected.
func NewLogSink(w io.Writer) *LogSink { return &LogSink{base: w, target: w} }

// Write writes p to the current target.
func (s *LogSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.target.Write(p)
}

// redirect sends writes to w and returns a function that restores the base writer.
func (s *LogSink) redirect(w io.Writer) (restore func()) {
	s.mu.Lock()
	s.target = w
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.target = s.base
		s.mu.Unlock()
	}
}

// underlying unwraps a LogSink so TTY detection sees the real writer.
func underlying(w io.Writer) io.Writer {
	if s, ok := w.(*LogSink); ok {
		return s.base
	}
	return w
}
