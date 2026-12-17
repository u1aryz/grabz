package hls

import (
	"context"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

// defaultTargetDuration is used when a live playlist has no usable EXT-X-TARGETDURATION.
const defaultTargetDuration = 2 * time.Second

// LiveOptions configures Record.
type LiveOptions struct {
	// Limiter bounds segments in flight. Record downloads one segment at a time, so
	// tracks recording together share a Limiter to stay within the -j budget.
	Limiter *Limiter
	Track   progress.Track
	// Warn reports problems that do not stop the recording, such as segments lost to a
	// playlist window that moved faster than the download.
	Warn func(string)
	// Reload fetches the current playlist. It defaults to reloading the playlist URL.
	Reload func(ctx context.Context) (*Media, error)
	// Wait sleeps for d and returns early with ctx's error. It defaults to a timer.
	Wait func(ctx context.Context, d time.Duration) error
}

// liveCursor remembers which media sequence number to download next.
type liveCursor struct {
	next    uint64
	started bool
	// gaps are the GAP sequence numbers of the current load, which the cursor steps over.
	gaps []uint64
}

// fresh returns the segments of one playlist load that were not downloaded yet, and how
// many sequence numbers fell out of the playlist window before they could be. The window
// spans the load's segments and its GAPs. A window that ends further behind the cursor
// than it is long is not a stale copy of an earlier load but a restarted media sequence:
// fresh then starts over from the window, as on the first load, and reports restarted.
func (c *liveCursor) fresh(segs []Segment, gaps []uint64) (fresh []Segment, lost uint64, restarted bool) {
	c.gaps = gaps
	c.skipGaps()
	if len(segs) == 0 {
		return nil, 0, false
	}
	first, last := segs[0].Seq, segs[len(segs)-1].Seq
	if len(gaps) > 0 {
		first, last = min(first, gaps[0]), max(last, gaps[len(gaps)-1])
	}
	if c.started && last+(last-first+1)+1 < c.next {
		c.started, restarted = false, true
	}
	if c.started && first > c.next {
		lost = first - c.next
	}
	for _, s := range segs {
		if !c.started || s.Seq >= c.next {
			fresh = append(fresh, s)
		}
	}
	return fresh, lost, restarted
}

// advance records that the segment with sequence number seq is written.
func (c *liveCursor) advance(seq uint64) {
	c.next, c.started = seq+1, true
	c.skipGaps()
}

func (c *liveCursor) skipGaps() {
	for c.started && slices.Contains(c.gaps, c.next) {
		c.next++
	}
}

// pollInterval is the target duration, halved when the last load had nothing new.
func pollInterval(target time.Duration, gotNew bool) time.Duration {
	if target <= 0 {
		target = defaultTargetDuration
	}
	if !gotNew {
		target /= 2
	}
	return target
}

func sameInit(a, b *Init) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.URL == b.URL && (a.Range == nil) == (b.Range == nil) && (a.Range == nil || *a.Range == *b.Range)
}

// Record downloads a live playlist from its current first segment until the playlist
// ends, an error occurs, or ctx ends. A cancelled ctx is a normal stop: Record returns
// nil, and everything written so far is complete segments. It returns the number of
// segments written.
func Record(ctx context.Context, c *httpx.Client, m *Media, w io.Writer, opt LiveOptions) (int, error) {
	if opt.Reload == nil {
		url := m.URL
		opt.Reload = func(ctx context.Context) (*Media, error) { return LoadMedia(ctx, c, url) }
	}
	if opt.Wait == nil {
		opt.Wait = sleep
	}
	f := &fetcher{c: c, keys: newKeyCache(c), track: opt.Track}
	var cur liveCursor
	var prevInit *Init
	written := 0
	for {
		fresh, lost, restarted := cur.fresh(m.Segments, m.Gaps)
		if restarted && opt.Warn != nil {
			opt.Warn(fmt.Sprintf("the media sequence restarted at %d; recording the new playlist window from its start", m.Segments[0].Seq))
		}
		if lost > 0 && opt.Warn != nil {
			opt.Warn(fmt.Sprintf("%d segment(s) left the playlist before they were downloaded; the recording has a gap", lost))
		}
		for _, seg := range fresh {
			init, data, err := fetchLive(ctx, f, opt.Limiter, seg, prevInit)
			if err != nil {
				if ctx.Err() != nil {
					return written, nil
				}
				return written, err
			}
			for _, b := range [][]byte{init, data} {
				if _, err := w.Write(b); err != nil {
					return written, err
				}
			}
			prevInit = seg.Init
			cur.advance(seg.Seq)
			written++
			opt.Track.SegmentDone()
		}
		if !m.Live {
			return written, nil
		}
		if err := opt.Wait(ctx, pollInterval(m.TargetDuration, len(fresh) > 0)); err != nil {
			return written, nil //nolint:nilerr // ctx ended: stop recording normally
		}
		next, err := opt.Reload(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return written, nil
			}
			return written, err
		}
		m = next
	}
}

// fetchLive downloads one segment, preceded by its init section when it differs from prev.
func fetchLive(ctx context.Context, f *fetcher, l *Limiter, seg Segment, prev *Init) (init, data []byte, err error) {
	if err := l.Acquire(ctx); err != nil {
		return nil, nil, err
	}
	defer l.Release()
	if seg.Init != nil && !sameInit(prev, seg.Init) {
		if init, err = f.blob(ctx, seg.Init.URL, seg.Init.Range, seg.Init.Key, seg.Init.Seq); err != nil {
			return nil, nil, err
		}
	}
	data, err = f.blob(ctx, seg.URL, seg.Range, seg.Key, seg.Seq)
	return init, data, err
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
