package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"strings"
	"time"

	"github.com/u1aryz/grabz/internal/direct"
	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/outfile"
	"github.com/u1aryz/grabz/internal/progress"
)

// ErrInterrupted is returned when the user interrupts a download.
var ErrInterrupted = fmt.Errorf("interrupted: %w", context.Canceled)

// Run downloads opts.URL. SIGINT cancels the download and removes temp files.
func Run(ctx context.Context, opts Options, stdout, stderr io.Writer) error {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()

	rep := progress.New(opts.Progress, stdout, stderr)
	defer rep.Close()

	err := run(ctx, opts, rep, stdout)
	if err != nil && ctx.Err() != nil {
		err = ErrInterrupted
	}
	if err != nil {
		_, kind := Classify(err)
		rep.Fail(kind, err.Error())
	}
	return err
}

func run(ctx context.Context, opts Options, rep progress.Reporter, stdout io.Writer) error {
	if opts.Remux {
		return &NotImplementedError{Feature: "--remux"}
	}
	if opts.Output != "" && !opts.List {
		if err := outfile.Check(opts.Output, opts.Force); err != nil {
			return err
		}
	}

	client := httpx.New(httpx.Config{
		Headers: opts.Headers, Referer: opts.Referer, UserAgent: opts.UserAgent,
		Retries: opts.Retries, Timeout: opts.Timeout,
	})

	kind := opts.Type
	if kind == KindAuto && hasPlaylistExt(opts.URL) {
		kind = KindHLS
	}
	var info direct.Info
	if kind != KindHLS {
		var err error
		if info, err = direct.Probe(ctx, client, opts.URL); err != nil {
			return err
		}
		if kind == KindAuto {
			isHLS, err := detectHLS(ctx, client, opts.URL, info)
			if err != nil {
				return err
			}
			if isHLS {
				kind = KindHLS
			}
		}
	}
	if kind == KindHLS {
		return downloadHLS(ctx, opts, client, rep, stdout)
	}
	if opts.List {
		return Usagef("--list needs an HLS playlist, but %s is not one", opts.URL)
	}
	return downloadDirect(ctx, opts, client, rep, info)
}

func downloadDirect(ctx context.Context, opts Options, client *httpx.Client, rep progress.Reporter, info direct.Info) error {
	final := opts.Output
	if final == "" {
		final = outfile.DefaultStem(opts.URL, time.Now()) + outfile.DirectExt(opts.URL, info.ContentType)
	}
	target, err := outfile.New(final, opts.Force)
	if err != nil {
		return err
	}
	defer target.Cleanup()

	concurrency := opts.Concurrency
	if !info.Ranged && concurrency > 1 {
		rep.Warn("server does not support Range requests; downloading with a single connection")
		concurrency = 1
	}

	rep.Start(progress.Start{
		URL: opts.URL, Kind: KindDirect.String(), Outputs: []string{target.Final},
		TotalBytes: info.Size, TotalSegments: progress.Unknown,
	})
	track := rep.Track("", info.Size, progress.Unknown)

	f, err := target.Create()
	if err != nil {
		return err
	}
	err = direct.Download(ctx, client, opts.URL, info, f, direct.Options{Concurrency: concurrency, Track: track})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := target.Commit(); err != nil {
		return err
	}
	track.Finish()
	slog.Info("saved", "path", target.Final)
	rep.Done([]string{target.Final})
	return nil
}

func hasPlaylistExt(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.EqualFold(path.Ext(u.Path), ".m3u8")
}

var playlistContentTypes = []string{"application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl"}

// detectHLS applies the Content-Type and #EXTM3U rules after the URL extension rule.
func detectHLS(ctx context.Context, c *httpx.Client, rawURL string, info direct.Info) (bool, error) {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(info.ContentType, ";", 2)[0]))
	for _, t := range playlistContentTypes {
		if ct == t {
			return true, nil
		}
	}
	const magic = "#EXTM3U"
	head := info.Head
	if len(head) == 0 || head[0] != '#' {
		return false, nil
	}
	if len(head) < len(magic) && info.Ranged {
		full, err := sniff(ctx, c, rawURL)
		if err != nil {
			return false, err
		}
		head = full
	}
	return bytes.HasPrefix(head, []byte(magic)), nil
}

// sniff fetches the first bytes of url without a Range header.
func sniff(ctx context.Context, c *httpx.Client, rawURL string) ([]byte, error) {
	var head []byte
	err := c.Fetch(ctx, rawURL, nil, func(resp *http.Response) error {
		b, err := io.ReadAll(io.LimitReader(resp.Body, int64(len("#EXTM3U"))))
		head = b
		return err
	})
	return head, err
}
