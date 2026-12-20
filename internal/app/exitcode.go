package app

import (
	"context"
	"errors"

	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/outfile"
	"github.com/u1aryz/grabz/internal/remux"
)

// Exit codes.
const (
	ExitOK          = 0
	ExitOther       = 1
	ExitUsage       = 2
	ExitHTTP        = 3
	ExitUnsupported = 4
	ExitRemux       = 5
	ExitInterrupted = 130
)

// errorClass is one row of the error to exit code table.
type errorClass struct {
	match func(error) bool
	code  int
	kind  string // error event code
}

func isType[T error](err error) bool {
	var target T
	return errors.As(err, &target)
}

// errorTable is the single place that maps errors to exit codes. First match wins.
var errorTable = []errorClass{
	{func(err error) bool { return errors.Is(err, context.Canceled) }, ExitInterrupted, "interrupted"},
	{isType[*UsageError], ExitUsage, "usage"},
	{isType[*outfile.ExistsError], ExitUsage, "usage"},
	{isType[*outfile.DirError], ExitUsage, "usage"},
	{isType[*httpx.Error], ExitHTTP, "http"},
	{isType[*hls.UnsupportedError], ExitUnsupported, "unsupported"},
	{isType[*remux.Error], ExitRemux, "remux"},
}

// Classify returns the exit code and error event code for err.
func Classify(err error) (code int, kind string) {
	if err == nil {
		return ExitOK, ""
	}
	for _, row := range errorTable {
		if row.match(err) {
			return row.code, row.kind
		}
	}
	return ExitOther, "internal"
}
