package progress

import (
	"fmt"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
)

type barReporter struct {
	p      *mpb.Progress
	mu     sync.Mutex
	bars   []*mpb.Bar
	remux  *mpb.Bar
	closed bool
}

func newBar(w io.Writer) *barReporter {
	return &barReporter{p: mpb.New(mpb.WithOutput(w), mpb.WithWidth(40))}
}

func (r *barReporter) Start(Start) {}

type barTrack struct {
	bar      *mpb.Bar
	bytes    atomic.Int64
	segments atomic.Int64
	sized    bool
}

func (t *barTrack) AddBytes(n int64) {
	cur := t.bytes.Add(n)
	if t.sized {
		t.bar.SetCurrent(cur)
	}
}

func (t *barTrack) SegmentDone() { t.segments.Add(1) }

func (t *barTrack) Finish() {
	if t.sized {
		t.bar.SetCurrent(t.bytes.Load())
	}
	t.bar.SetTotal(-1, true)
}

func (r *barReporter) Track(name string, totalBytes int64, _ int) Track {
	t := &barTrack{sized: totalBytes > 0}
	opts := []mpb.BarOption{mpb.PrependDecorators(decor.Name(name, decor.WCSyncSpaceR))}
	if t.sized {
		t.bar = r.p.AddBar(totalBytes, append(opts,
			mpb.PrependDecorators(decor.CountersKibiByte("% .1f / % .1f")),
			mpb.AppendDecorators(
				decor.AverageSpeed(decor.SizeB1024(0), "% .1f", decor.WCSyncSpace),
				decor.AverageETA(decor.ET_STYLE_GO, decor.WCSyncSpace),
			),
		)...)
	} else {
		t.bar = r.p.AddSpinner(0, append(opts,
			mpb.PrependDecorators(decor.Any(func(decor.Statistics) string {
				s := fmt.Sprintf("%.1f MiB", float64(t.bytes.Load())/(1<<20))
				if n := t.segments.Load(); n > 0 {
					s += fmt.Sprintf(" %d segments", n)
				}
				return s
			})),
			mpb.AppendDecorators(decor.Elapsed(decor.ET_STYLE_GO, decor.WCSyncSpace)),
		)...)
	}
	r.mu.Lock()
	r.bars = append(r.bars, t.bar)
	r.mu.Unlock()
	return t
}

func (r *barReporter) Warn(msg string) { slog.Warn(msg) }

func (r *barReporter) RemuxStart() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.remux = r.p.AddSpinner(0, mpb.PrependDecorators(decor.Name("remuxing")),
		mpb.AppendDecorators(decor.Elapsed(decor.ET_STYLE_GO, decor.WCSyncSpace)))
	r.bars = append(r.bars, r.remux)
}

func (r *barReporter) RemuxDone() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.remux != nil {
		r.remux.SetTotal(-1, true)
	}
}

func (r *barReporter) Done([]string)     {}
func (r *barReporter) Fail(_, _ string) {}

func (r *barReporter) Close() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	for _, b := range r.bars {
		b.Abort(false)
	}
	r.mu.Unlock()
	r.p.Wait()
}
