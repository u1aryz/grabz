package app

import (
	"context"
	"io"
	"log/slog"
	"path/filepath"
	"time"

	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/outfile"
	"github.com/u1aryz/grabz/internal/progress"
)

func downloadHLS(ctx context.Context, opts Options, client *httpx.Client, rep progress.Reporter, stdout io.Writer) error {
	pl, err := hls.Load(ctx, client, opts.URL)
	if err != nil {
		return err
	}
	if opts.List {
		return listVariants(stdout, opts, pl)
	}
	media := pl.Media
	if pl.Master != nil {
		i, err := pl.Master.Select(opts.Quality)
		if err != nil {
			return err
		}
		v := pl.Master.Variants[i]
		slog.Debug("selected variant", "url", v.URL, "bandwidth", v.Bandwidth, "height", v.Height)
		if media, err = hls.LoadMedia(ctx, client, v.URL); err != nil {
			return err
		}
	}
	if media.Live {
		return &NotImplementedError{Feature: "live HLS recording"}
	}
	if len(media.Segments) == 0 {
		return Usagef("playlist %s has no downloadable segments", media.URL)
	}

	final := opts.Output
	if final == "" {
		final = outfile.DefaultStem(opts.URL, time.Now()) + media.Container.DefaultExt()
	} else if ext := filepath.Ext(final); !media.Container.CompatibleExt(ext) {
		return Usagef("output extension %q does not match the %s stream; use %s, or add --remux to convert",
			ext, media.Container, media.Container.DefaultExt())
	}
	target, err := outfile.New(final, opts.Force)
	if err != nil {
		return err
	}
	defer target.Cleanup()

	rep.Start(progress.Start{
		URL: opts.URL, Kind: KindHLS.String(), Outputs: []string{target.Final},
		TotalBytes: progress.Unknown, TotalSegments: len(media.Segments),
	})
	track := rep.Track("video", progress.Unknown, len(media.Segments))

	f, err := target.Create()
	if err != nil {
		return err
	}
	err = hls.Download(ctx, client, media, f, hls.DownloadOptions{Limiter: hls.NewLimiter(opts.Concurrency), Track: track})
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
