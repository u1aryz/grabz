package cli

import (
	"bytes"
	"errors"
	"log/slog"
	"testing"
	"time"
)

func TestLineHandlerFormat(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(newLineHandler(&buf, slog.LevelInfo))
	log.Debug("hidden")
	log.With("track", "audio").Warn("retrying", "attempt", "1/3", "wait", 412300*time.Microsecond, "err", errors.New("GET u: HTTP 503"))
	log.Info("saved", "path", "out.ts")
	want := "WARN retrying track=audio attempt=1/3 wait=412ms err=\"GET u: HTTP 503\"\n" +
		"INFO saved path=out.ts\n"
	if got := buf.String(); got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
