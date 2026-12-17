package progress

import (
	"encoding/json"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

const jsonInterval = 500 * time.Millisecond

type jsonReporter struct {
	mu     sync.Mutex
	enc    *json.Encoder
	now    func() time.Time
	every  time.Duration
	tracks []*jsonTrack

	started   time.Time
	lastTime  time.Time
	lastBytes int64
	lastSegs  int64
	emitted   bool
	// pending holds the warnings raised before Start, which must come after the start event.
	pending   []warningEvent
	stop      chan struct{}
	stopped   chan struct{}
	closeOnce sync.Once
}

func newJSON(w io.Writer) *jsonReporter {
	return &jsonReporter{enc: json.NewEncoder(w), now: time.Now, every: jsonInterval}
}

type jsonTrack struct {
	totalBytes    int64
	totalSegments int
	bytes         atomic.Int64
	segments      atomic.Int64
	finished      atomic.Bool
}

func (t *jsonTrack) AddBytes(n int64) { t.bytes.Add(n) }
func (t *jsonTrack) SegmentDone()     { t.segments.Add(1) }
func (t *jsonTrack) Finish()          { t.finished.Store(true) }

type event struct {
	Type string `json:"type"`
	Time string `json:"time"`
}

type startEvent struct {
	event
	URL           string   `json:"url"`
	Kind          string   `json:"kind"`
	Live          bool     `json:"live"`
	Outputs       []string `json:"outputs"`
	TotalBytes    *int64   `json:"total_bytes"`
	TotalSegments *int     `json:"total_segments"`
}

type progressEvent struct {
	event
	DownloadedBytes   int64    `json:"downloaded_bytes"`
	TotalBytes        *int64   `json:"total_bytes"`
	CompletedSegments int64    `json:"completed_segments"`
	TotalSegments     *int     `json:"total_segments"`
	SpeedBPS          *float64 `json:"speed_bps"`
	ETASeconds        *float64 `json:"eta_seconds"`
}

type warningEvent struct {
	event
	Message string `json:"message"`
}

type remuxEvent struct {
	event
	Status string `json:"status"`
}

type doneEvent struct {
	event
	Outputs        []string `json:"outputs"`
	Bytes          int64    `json:"bytes"`
	ElapsedSeconds float64  `json:"elapsed_seconds"`
}

type errorEvent struct {
	event
	Code    string `json:"code"`
	Message string `json:"message"`
}

func orNull[T comparable](v, unknown T) *T {
	if v == unknown {
		return nil
	}
	return &v
}

func (r *jsonReporter) ev(typ string) event {
	return event{Type: typ, Time: r.now().Format(time.RFC3339)}
}

// emit writes one event. Callers hold r.mu.
func (r *jsonReporter) emit(v any) {
	if err := r.enc.Encode(v); err != nil {
		slog.Debug("write progress event", "err", err)
	}
}

func (r *jsonReporter) Start(s Start) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.started = r.now()
	r.lastTime = r.started
	r.emit(startEvent{
		event: r.ev("start"), URL: s.URL, Kind: s.Kind, Live: s.Live, Outputs: s.Outputs,
		TotalBytes: orNull(s.TotalBytes, Unknown), TotalSegments: orNull(s.TotalSegments, Unknown),
	})
	r.flushPending()
	r.stop = make(chan struct{})
	r.stopped = make(chan struct{})
	go r.tick(r.stop, r.stopped)
}

func (r *jsonReporter) tick(stop, stopped chan struct{}) {
	defer close(stopped)
	t := time.NewTicker(r.every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			r.mu.Lock()
			if !r.allFinished() {
				r.emitProgress(false)
			}
			r.mu.Unlock()
		}
	}
}

func (r *jsonReporter) Track(_ string, totalBytes int64, totalSegments int) Track {
	t := &jsonTrack{totalBytes: totalBytes, totalSegments: totalSegments}
	r.mu.Lock()
	r.tracks = append(r.tracks, t)
	r.mu.Unlock()
	return t
}

// totals aggregates all tracks. Callers hold r.mu.
func (r *jsonReporter) totals() (bytes, segs, totalBytes int64, totalSegs int) {
	totalBytes, totalSegs = 0, 0
	bytesKnown, segsKnown := len(r.tracks) > 0, len(r.tracks) > 0
	for _, t := range r.tracks {
		bytes += t.bytes.Load()
		segs += t.segments.Load()
		if t.totalBytes == Unknown {
			bytesKnown = false
		}
		if t.totalSegments == Unknown {
			segsKnown = false
		}
		totalBytes += t.totalBytes
		totalSegs += t.totalSegments
	}
	if !bytesKnown {
		totalBytes = Unknown
	}
	if !segsKnown {
		totalSegs = Unknown
	}
	return bytes, segs, totalBytes, totalSegs
}

// allFinished reports whether every track has finished, so the counters can no longer
// change. Callers hold r.mu.
func (r *jsonReporter) allFinished() bool {
	for _, t := range r.tracks {
		if !t.finished.Load() {
			return false
		}
	}
	return len(r.tracks) > 0
}

// emitProgress writes a progress event. Callers hold r.mu.
func (r *jsonReporter) emitProgress(final bool) {
	now := r.now()
	bytes, segs, totalBytes, totalSegs := r.totals()
	var speed float64
	if final {
		speed = rate(bytes, now.Sub(r.started))
	} else {
		speed = rate(bytes-r.lastBytes, now.Sub(r.lastTime))
	}
	r.lastTime, r.lastBytes, r.lastSegs, r.emitted = now, bytes, segs, true

	ev := progressEvent{
		event: r.ev("progress"), DownloadedBytes: bytes, CompletedSegments: segs,
		TotalBytes: orNull(totalBytes, Unknown), TotalSegments: orNull(totalSegs, Unknown),
	}
	if speed > 0 {
		ev.SpeedBPS = &speed
	}
	var eta float64
	switch {
	case final:
		ev.ETASeconds = new(float64)
	case totalBytes != Unknown && speed > 0:
		eta = float64(max(totalBytes-bytes, 0)) / speed
		ev.ETASeconds = &eta
	case totalSegs != Unknown && segs > 0:
		eta = now.Sub(r.started).Seconds() / float64(segs) * float64(max(int64(totalSegs)-segs, 0))
		ev.ETASeconds = &eta
	}
	r.emit(ev)
}

func rate(n int64, d time.Duration) float64 {
	if d <= 0 || n <= 0 {
		return 0
	}
	return float64(n) / d.Seconds()
}

func (r *jsonReporter) Warn(msg string) {
	slog.Warn(msg)
	r.mu.Lock()
	defer r.mu.Unlock()
	ev := warningEvent{event: r.ev("warning"), Message: msg}
	if r.started.IsZero() {
		r.pending = append(r.pending, ev)
		return
	}
	r.emit(ev)
}

// flushPending writes the warnings held back before Start. Callers hold r.mu.
func (r *jsonReporter) flushPending() {
	for _, ev := range r.pending {
		r.emit(ev)
	}
	r.pending = nil
}

func (r *jsonReporter) RemuxStart() { r.remux("start") }
func (r *jsonReporter) RemuxDone()  { r.remux("done") }

func (r *jsonReporter) remux(status string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.emit(remuxEvent{event: r.ev("remux"), Status: status})
}

func (r *jsonReporter) halt() {
	r.closeOnce.Do(func() {
		if r.stop != nil {
			close(r.stop)
			<-r.stopped
		}
	})
}

func (r *jsonReporter) Done(outputs []string) {
	r.halt()
	r.mu.Lock()
	defer r.mu.Unlock()
	bytes, segs, _, _ := r.totals()
	// A tick that already reported the final counters is the end-of-download event.
	if !r.emitted || bytes != r.lastBytes || segs != r.lastSegs {
		r.emitProgress(true)
	}
	r.emit(doneEvent{
		event: r.ev("done"), Outputs: outputs, Bytes: bytes,
		ElapsedSeconds: r.now().Sub(r.started).Seconds(),
	})
}

func (r *jsonReporter) Fail(code, msg string) {
	r.halt()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushPending()
	r.emit(errorEvent{event: r.ev("error"), Code: code, Message: msg})
}

func (r *jsonReporter) Close() {
	r.halt()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flushPending()
}
