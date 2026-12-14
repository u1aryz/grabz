package progress

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"

	"github.com/vbauerster/mpb/v8"
	"github.com/vbauerster/mpb/v8/decor"
)

type barReporter struct {
	p       *mpb.Progress
	restore func()
	mu      sync.Mutex
	bars    []*mpb.Bar
	remux   *mpb.Bar
	closed  bool
}

func newBar(w io.Writer) *barReporter {
	f, ok := underlying(w).(*os.File)
	return newBarMode(w, ok && term.IsTerminal(int(f.Fd()))) //nolint:gosec // fd fits in int
}

// newBarMode builds a bar reporter. live means w is a terminal that mpb redraws, so log
// lines go through mpb to print above the bars; on a non-terminal mpb never flushes them.
func newBarMode(w io.Writer, live bool) *barReporter {
	r := &barReporter{}
	opts := []mpb.ContainerOption{mpb.WithOutput(underlying(w)), mpb.WithWidth(40)}
	if live {
		opts = append(opts, mpb.WithAutoRefresh())
	}
	r.p = mpb.New(opts...)
	if sink, ok := w.(*LogSink); ok && live {
		r.restore = sink.redirect(r.p)
	}
	return r
}

func (r *barReporter) Start(Start) {}

type barTrack struct {
	bar      *mpb.Bar
	bytes    atomic.Int64
	segments atomic.Int64
	sized    bool
	segSized bool
}

func (t *barTrack) AddBytes(n int64) {
	cur := t.bytes.Add(n)
	if t.sized {
		t.bar.SetCurrent(cur)
	}
}

func (t *barTrack) SegmentDone() {
	t.segments.Add(1)
	if t.segSized {
		t.bar.Increment()
	}
}

func (t *barTrack) Finish() {
	if t.sized {
		t.bar.SetCurrent(t.bytes.Load())
	}
	t.bar.SetTotal(-1, true)
}

func (r *barReporter) Track(name string, totalBytes int64, totalSegments int) Track {
	t := &barTrack{sized: totalBytes > 0}
	t.segSized = !t.sized && totalSegments > 0
	label := decor.Name(name, decor.WCSyncSpaceR)
	start := time.Now()
	switch {
	case t.segSized:
		t.bar = r.p.AddBar(int64(totalSegments),
			mpb.PrependDecorators(
				label,
				decor.Any(func(s decor.Statistics) string { return fmt.Sprintf("%d/%d seg", s.Current, s.Total) }, decor.WCSyncSpace),
				decor.Any(func(decor.Statistics) string { return fmt.Sprintf("% .1f", decor.SizeB1024(t.bytes.Load())) }, decor.WCSyncSpace),
			),
			mpb.AppendDecorators(
				decor.Any(func(decor.Statistics) string {
					return fmt.Sprintf("% .1f/s", decor.SizeB1024(float64(t.bytes.Load())/max(time.Since(start).Seconds(), 0.001)))
				}, decor.WCSyncSpace),
				decor.AverageETA(decor.ET_STYLE_GO, decor.WCSyncSpace),
			),
		)
	case t.sized:
		t.bar = r.p.AddBar(totalBytes,
			mpb.PrependDecorators(label, decor.CountersKibiByte("% .1f / % .1f")),
			mpb.AppendDecorators(
				decor.AverageSpeed(decor.SizeB1024(0), "% .1f", decor.WCSyncSpace),
				decor.AverageETA(decor.ET_STYLE_GO, decor.WCSyncSpace),
			),
		)
	default:
		t.bar = r.p.AddSpinner(0,
			mpb.PrependDecorators(label, decor.Any(func(decor.Statistics) string {
				s := fmt.Sprintf("%.1f MiB", float64(t.bytes.Load())/(1<<20))
				if n := t.segments.Load(); n > 0 {
					s += fmt.Sprintf(" %d segments", n)
				}
				return s
			})),
			mpb.AppendDecorators(decor.Elapsed(decor.ET_STYLE_GO, decor.WCSyncSpace)),
		)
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
	r.remux = r.p.AddSpinner(0,
		mpb.BarFillerOnComplete("✓"), mpb.BarFillerOnAbort("✗"),
		mpb.PrependDecorators(decor.Name("remuxing")),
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

func (r *barReporter) Done([]string)    {}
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
	if r.restore != nil {
		r.restore()
	}
	r.p.Wait()
}
