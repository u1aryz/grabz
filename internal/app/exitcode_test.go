package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/outfile"
	"github.com/u1aryz/grabz/internal/remux"
)

func TestClassify(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		code int
		kind string
	}{
		{"nil", nil, 0, ""},
		{"usage", Usagef("bad"), 2, "usage"},
		{"exists", fmt.Errorf("x: %w", &outfile.ExistsError{Path: "a"}), 2, "usage"},
		{"dir", fmt.Errorf("x: %w", &outfile.DirError{Path: "a"}), 2, "usage"},
		{"http", fmt.Errorf("x: %w", &httpx.Error{URL: "u", Status: 500}), 3, "http"},
		{"unsupported", fmt.Errorf("x: %w", &hls.UnsupportedError{Reason: "SAMPLE-AES"}), 4, "unsupported"},
		{"canceled", fmt.Errorf("x: %w", context.Canceled), 130, "interrupted"},
		{"remux", fmt.Errorf("x: %w", &remux.Error{Msg: "ffmpeg failed"}), 5, "remux"},
		{"other", errors.New("boom"), 1, "internal"},
	} {
		code, kind := Classify(c.err)
		if code != c.code || kind != c.kind {
			t.Errorf("%s: got %d %q, want %d %q", c.name, code, kind, c.code, c.kind)
		}
	}
}
