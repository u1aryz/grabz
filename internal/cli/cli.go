// Package cli defines the grabz command line and turns flags into app.Options.
package cli

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	ucli "github.com/urfave/cli/v3"

	"github.com/u1aryz/grabz/internal/app"
	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/progress"
)

const (
	minConcurrency = 1
	maxConcurrency = 64
)

// Run parses args (including the program name), runs grabz and returns the exit code.
func Run(ctx context.Context, version string, args []string, stdout, stderr io.Writer) int {
	var runErr error
	cmd := &ucli.Command{
		Name:                          "grabz",
		Usage:                         "download a video from a URL (HLS or direct file)",
		UsageText:                     "grabz [flags] <URL>",
		HideHelpCommand:               true,
		CustomRootCommandHelpTemplate: ucli.RootCommandHelpTemplate + helpFooter,
		// Header values such as Accept-Language contain commas.
		DisableSliceFlagSeparator: true,
		Writer:                    stdout,
		ErrWriter:                 stderr,
		Flags:                     flags(version),
		ExitErrHandler:            func(context.Context, *ucli.Command, error) {},
		Action: func(ctx context.Context, c *ucli.Command) error {
			if c.Bool("version") {
				_, _ = fmt.Fprintln(stdout, "grabz", version)
				return nil
			}
			opts, err := parseOptions(c)
			if err != nil {
				runErr = err
				if opts.Progress == progress.ModeJSON {
					progress.New(progress.ModeJSON, stdout, stderr).Fail("usage", err.Error())
				}
				return nil
			}
			sink := progress.NewLogSink(stderr)
			setupLogging(sink, c.Bool("verbose"), c.Bool("quiet"))
			runErr = app.Run(ctx, opts, stdout, sink)
			return nil
		},
	}
	jsonMode := progressIsJSON(args[1:])
	if jsonMode {
		cmd.OnUsageError = func(_ context.Context, _ *ucli.Command, err error, _ bool) error { return err }
	}
	if err := cmd.Run(ctx, args); err != nil {
		runErr = app.Usagef("%v", err)
		if jsonMode {
			progress.New(progress.ModeJSON, stdout, stderr).Fail("usage", runErr.Error())
		}
	}
	if runErr == nil {
		return app.ExitOK
	}
	code, _ := app.Classify(runErr)
	_, _ = fmt.Fprintf(stderr, "grabz: %v\n", runErr)
	return code
}

var helpFooter = fmt.Sprintf(`
JSON OUTPUT (--progress json):
   stdout gets one NDJSON event per line; logs go to stderr. Every event has "type" and "time".
   start     url, kind (hls|direct), live, outputs, total_bytes, total_segments
   progress  downloaded_bytes, total_bytes, completed_segments, total_segments, speed_bps, eta_seconds
   warning   message
   remux     status (start|done)
   done      outputs, bytes, elapsed_seconds
   list      url, variants (with --list)
   error     code (usage|http|unsupported|remux|interrupted|internal), message
   A partial live or unknown-size recording can end with "done" followed by "error".

EXIT CODES:
   %-4d success (including SIGINT that saved a live or unknown-size recording)
   %-4d other error
   %-4d usage error (bad arguments, output already exists without --force)
   %-4d HTTP or network error after retries
   %-4d unsupported input (DRM, SAMPLE-AES, ...)
   %-4d ffmpeg / remux failure
   %-4d interrupted by SIGINT or SIGTERM
`,
	app.ExitOK, app.ExitOther, app.ExitUsage, app.ExitHTTP, app.ExitUnsupported, app.ExitRemux, app.ExitInterrupted)

// progressIsJSON reports whether args ask for --progress json. It reads the raw arguments
// because a flag that fails to parse stops urfave/cli before it reaches the later flags.
func progressIsJSON(args []string) bool {
	var value string
	for i := 0; i < len(args) && args[i] != "--"; i++ {
		name, v, inline := strings.Cut(args[i], "=")
		if name != "--progress" && name != "-progress" {
			continue
		}
		if !inline && i+1 < len(args) {
			i++
			v = args[i]
		}
		value = v
	}
	mode, err := progress.ParseMode(value)
	return err == nil && mode == progress.ModeJSON
}

func flags(version string) []ucli.Flag {
	return []ucli.Flag{
		&ucli.StringFlag{Name: "output", Aliases: []string{"o"}, Usage: "output file path"},
		&ucli.BoolFlag{Name: "force", Aliases: []string{"f"}, Usage: "overwrite an existing output file"},
		&ucli.IntFlag{Name: "concurrency", Aliases: []string{"j"}, Value: 4, Usage: "parallel connections (1-64)"},
		&ucli.StringFlag{Name: "type", Usage: "force the stream type: hls or direct"},
		&ucli.StringFlag{Name: "referer", Usage: "Referer header for all requests"},
		&ucli.StringSliceFlag{Name: "header", Aliases: []string{"H"}, Usage: "extra request header \"K: V\" (repeatable)"},
		&ucli.StringFlag{Name: "user-agent", Value: "grabz/" + version, Usage: "User-Agent header"},
		&ucli.IntFlag{Name: "retries", Value: 5, Usage: "retries per request"},
		&ucli.DurationFlag{Name: "timeout", Value: 30 * time.Second, Usage: "dial, TLS, header and read-stall timeout"},
		&ucli.BoolFlag{Name: "remux", Usage: "remux the result with ffmpeg"},
		&ucli.StringFlag{Name: "ffmpeg", Sources: ucli.EnvVars("GRABZ_FFMPEG"), Usage: "path to ffmpeg"},
		&ucli.StringFlag{Name: "quality", Value: "best", Usage: "HLS variant: best, worst or a max height"},
		&ucli.BoolFlag{Name: "list", Usage: "list HLS variants and exit"},
		&ucli.StringFlag{Name: "audio-lang", Usage: "HLS audio rendition language"},
		&ucli.DurationFlag{Name: "duration", Usage: "maximum live recording time (without it, live recording runs until ENDLIST or SIGINT)"},
		&ucli.StringFlag{Name: "progress", Value: "auto", Usage: "progress output: auto, bar, json or none"},
		&ucli.BoolFlag{Name: "verbose", Aliases: []string{"v"}, Usage: "debug logging"},
		&ucli.BoolFlag{Name: "quiet", Aliases: []string{"q"}, Usage: "errors only"},
		&ucli.BoolFlag{Name: "version", Usage: "print version"},
	}
}

// parseOptions validates flags into app.Options. On error it still returns the progress
// mode when that flag parsed, so the error can be reported in that format.
func parseOptions(c *ucli.Command) (app.Options, error) {
	var o app.Options
	var err error
	if o.Progress, err = progress.ParseMode(c.String("progress")); err != nil {
		return o, app.Usagef("%v", err)
	}
	if o.Progress == progress.ModeAuto && c.Bool("quiet") {
		o.Progress = progress.ModeNone
	}

	if c.NArg() != 1 {
		return o, app.Usagef("expected exactly one URL, got %d arguments", c.NArg())
	}
	o.URL = c.Args().First()
	if u, err := url.Parse(o.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return o, app.Usagef("invalid URL %q (want http:// or https://)", o.URL)
	}

	o.Output = c.String("output")
	o.Force = c.Bool("force")
	if o.Concurrency = c.Int("concurrency"); o.Concurrency < minConcurrency || o.Concurrency > maxConcurrency {
		return o, app.Usagef("--concurrency must be between %d and %d", minConcurrency, maxConcurrency)
	}
	o.ConcurrencySet = c.IsSet("concurrency")
	if o.Type, err = parseKind(c.String("type")); err != nil {
		return o, err
	}
	if o.Referer = c.String("referer"); hasCTL(o.Referer) {
		return o, app.Usagef("--referer contains a control character")
	}
	if o.Headers, err = parseHeaders(c.StringSlice("header")); err != nil {
		return o, err
	}
	if o.UserAgent = c.String("user-agent"); hasCTL(o.UserAgent) {
		return o, app.Usagef("--user-agent contains a control character")
	}
	if o.Retries = c.Int("retries"); o.Retries < 0 {
		return o, app.Usagef("--retries must be 0 or greater")
	}
	if o.Timeout = c.Duration("timeout"); o.Timeout <= 0 {
		return o, app.Usagef("--timeout must be greater than 0")
	}
	o.Remux = c.Bool("remux")
	o.FFmpeg = c.String("ffmpeg")
	if o.Quality, err = hls.ParseQuality(c.String("quality")); err != nil {
		return o, app.Usagef("--quality: %v", err)
	}
	o.List = c.Bool("list")
	o.AudioLang = c.String("audio-lang")
	if c.IsSet("duration") {
		if o.Duration = c.Duration("duration"); o.Duration <= 0 {
			return o, app.Usagef("--duration must be greater than 0")
		}
	}
	return o, nil
}

func parseKind(s string) (app.Kind, error) {
	switch strings.ToLower(s) {
	case "":
		return app.KindAuto, nil
	case "hls":
		return app.KindHLS, nil
	case "direct":
		return app.KindDirect, nil
	}
	return 0, app.Usagef("--type must be hls or direct, got %q", s)
}

func parseHeaders(raw []string) (http.Header, error) {
	h := http.Header{}
	for _, line := range raw {
		name, value, ok := strings.Cut(line, ":")
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if !ok || name == "" || strings.Trim(name, headerNameChars) != "" {
			return nil, app.Usagef("invalid header %q (want \"Name: value\")", line)
		}
		if hasCTL(value) {
			return nil, app.Usagef("header %q contains a control character", line)
		}
		h.Add(name, value)
	}
	return h, nil
}

// headerNameChars are the characters of an RFC 9110 token, the syntax of a header name.
const headerNameChars = "!#$%&'*+-.^_`|~0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"

// hasCTL reports whether s contains a control character other than HTAB, which RFC 9110
// forbids in a header value.
func hasCTL(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 && r != '\t' || r == 0x7f })
}

func setupLogging(w io.Writer, verbose, quiet bool) {
	level := slog.LevelInfo
	switch {
	case verbose:
		level = slog.LevelDebug
	case quiet:
		level = slog.LevelError
	}
	slog.SetDefault(slog.New(newLineHandler(w, level)))
}

// Main runs the CLI against the process environment and returns the exit code.
func Main(version string) int {
	return Run(context.Background(), version, os.Args, os.Stdout, os.Stderr)
}
