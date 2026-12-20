package app

import (
	"context"
	"errors"
	"fmt"

	"golang.org/x/sync/errgroup"

	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/progress"
)

var errNoLiveSegments = errors.New("the live stream ended before any segment was recorded")

// fetchTracks downloads all tracks concurrently into their raw files. Tracks share one
// limiter so the requests in flight stay within -j. A live recording ends on ENDLIST,
// --duration or SIGINT, and any of these is success.
//
// When a live fetch fails after at least one segment was recorded, the recording is
// kept: fetchTracks warns and returns the error as lost, with a nil err, so the caller
// can finalize the output and then report lost.
func (s *session) fetchTracks(ctx context.Context, tracks []*hlsTrack, live bool) (lost, err error) {
	size := s.opts.Concurrency
	if live {
		// Each track downloads one segment at a time.
		if size > len(tracks) {
			if s.opts.ConcurrencySet {
				s.rep.Warn(fmt.Sprintf("live recording downloads one segment at a time per track; ignoring -j %d", size))
			}
			size = len(tracks)
		}
		if s.opts.Duration > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, s.opts.Duration)
			defer cancel()
		}
	}
	limiter := hls.NewLimiter(size)

	g, gctx := errgroup.WithContext(ctx)
	for _, t := range tracks {
		total := progress.Unknown
		if !live {
			total = len(t.media.Segments)
		}
		t.track = s.rep.Track(t.name, progress.Unknown, total)
		g.Go(func() error { return s.fetchTrack(gctx, t, limiter, live) })
	}
	waitErr := g.Wait()
	var recorded, total int
	for _, t := range tracks {
		if t.written > 0 {
			recorded++
			total += t.written
		}
	}
	if waitErr != nil {
		if !live || recorded == 0 {
			return nil, waitErr
		}
		lost = waitErr
		s.rep.Warn(fmt.Sprintf("the live recording stopped early (%v); saving the %d segment(s) recorded so far", waitErr, total))
	} else if live && recorded == 0 {
		if err := ctx.Err(); errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, errNoLiveSegments
	}
	if live && recorded < len(tracks) {
		for _, t := range tracks {
			if t.written == 0 {
				s.rep.Warn(fmt.Sprintf("the %s track recorded no segments; omitting it from the saved output", t.name))
			}
		}
	}
	for _, t := range tracks {
		t.track.Finish()
	}
	return lost, nil
}

func (s *session) fetchTrack(ctx context.Context, t *hlsTrack, limiter *hls.Limiter, live bool) error {
	f, err := t.target.Create()
	if err != nil {
		return err
	}
	if live {
		t.written, err = hls.Record(ctx, s.client, t.media, f, hls.LiveOptions{
			Limiter: limiter, Track: t.track,
			Warn: func(msg string) { s.rep.Warn(t.name + ": " + msg) },
		})
	} else {
		err = hls.Download(ctx, s.client, t.media, f, hls.DownloadOptions{Limiter: limiter, Track: t.track})
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}
