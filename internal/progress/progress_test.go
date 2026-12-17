package progress

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuf) lines() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(s.b.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			panic(err)
		}
		out = append(out, m)
	}
	return out
}

func TestParseMode(t *testing.T) {
	for in, want := range map[string]Mode{"auto": ModeAuto, "BAR": ModeBar, "json": ModeJSON, "none": ModeNone} {
		if got, err := ParseMode(in); err != nil || got != want {
			t.Errorf("%s: %v %v", in, got, err)
		}
	}
	if _, err := ParseMode("x"); err == nil {
		t.Error("want error")
	}
}

func TestAutoWithoutTTYIsNone(t *testing.T) {
	if _, ok := New(ModeAuto, &bytes.Buffer{}, &bytes.Buffer{}).(none); !ok {
		t.Fatal("auto on a non-terminal must be none")
	}
}

func TestJSONEvents(t *testing.T) {
	var out syncBuf
	r := newJSON(&out)
	r.every = 10 * time.Millisecond
	r.Start(Start{URL: "http://x/v.mp4", Kind: "direct", Outputs: []string{"v.mp4"}, TotalBytes: 100, TotalSegments: Unknown})
	tr := r.Track("", 100, Unknown)
	tr.AddBytes(40)
	time.Sleep(60 * time.Millisecond)
	tr.AddBytes(60)
	tr.Finish()
	r.Warn("careful")
	r.Done([]string{"v.mp4"})
	r.Close()

	ev := out.lines()
	if ev[0]["type"] != "start" || ev[0]["kind"] != "direct" || ev[0]["total_bytes"] != float64(100) || ev[0]["total_segments"] != nil {
		t.Fatalf("start: %v", ev[0])
	}
	last := ev[len(ev)-1]
	if last["type"] != "done" || last["bytes"] != float64(100) {
		t.Fatalf("done: %v", last)
	}
	prev := ev[len(ev)-2]
	if prev["type"] != "progress" || prev["downloaded_bytes"] != float64(100) || prev["eta_seconds"] != float64(0) {
		t.Fatalf("final progress: %v", prev)
	}
	var sawWarning bool
	for _, e := range ev {
		if e["time"] == nil {
			t.Errorf("missing time: %v", e)
		}
		sawWarning = sawWarning || (e["type"] == "warning" && e["message"] == "careful")
	}
	if !sawWarning {
		t.Error("no warning event")
	}
}

func TestJSONAggregatesTracksAndNullsUnknown(t *testing.T) {
	var out syncBuf
	r := newJSON(&out)
	r.Start(Start{Kind: "hls", TotalBytes: Unknown, TotalSegments: 5})
	a := r.Track("video", Unknown, 3)
	b := r.Track("audio", Unknown, 2)
	a.AddBytes(10)
	b.AddBytes(5)
	a.SegmentDone()
	b.SegmentDone()
	r.Done([]string{"a", "b"})
	ev := out.lines()
	p := ev[len(ev)-2]
	if p["downloaded_bytes"] != float64(15) || p["total_bytes"] != nil || p["total_segments"] != float64(5) || p["completed_segments"] != float64(2) {
		t.Fatalf("progress: %v", p)
	}
}

func TestJSONWarningBeforeStartIsNotLost(t *testing.T) {
	var out syncBuf
	r := newJSON(&out)
	r.Warn("early")
	r.Fail("usage", "bad")
	r.Close()
	ev := out.lines()
	if len(ev) != 2 || ev[0]["type"] != "warning" || ev[0]["message"] != "early" || ev[1]["type"] != "error" {
		t.Fatalf("events: %v", ev)
	}

	out = syncBuf{}
	r = newJSON(&out)
	r.Warn("early")
	r.Close()
	if ev := out.lines(); len(ev) != 1 || ev[0]["message"] != "early" {
		t.Fatalf("events: %v", ev)
	}
}

func TestJSONError(t *testing.T) {
	var out syncBuf
	r := newJSON(&out)
	r.Fail("http", "boom")
	e := out.lines()[0]
	if e["type"] != "error" || e["code"] != "http" || e["message"] != "boom" {
		t.Fatalf("%v", e)
	}
}

func TestBarRendersAndCloses(t *testing.T) {
	var out syncBuf
	r := newBar(&out)
	tr := r.Track("video", 1024, Unknown)
	tr.AddBytes(1024)
	tr.Finish()
	sp := r.Track("live", Unknown, Unknown)
	sp.AddBytes(10)
	sp.SegmentDone()
	r.RemuxStart()
	r.RemuxDone()
	done := make(chan struct{})
	go func() { r.Close(); r.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung")
	}
}

func TestBarRoutesLogsThroughProgressWriter(t *testing.T) {
	var out syncBuf
	sink := NewLogSink(&out)
	r := newBarMode(sink, true)
	track := r.Track("video", Unknown, 2)
	if _, err := sink.Write([]byte("warn: during bar\n")); err != nil {
		t.Fatal(err)
	}
	track.SegmentDone()
	track.SegmentDone()
	track.Finish()
	r.Close()
	if _, err := sink.Write([]byte("after close\n")); err != nil {
		t.Fatal(err)
	}
	got := out.b.String()
	if !strings.Contains(got, "warn: during bar\n") || !strings.HasSuffix(got, "after close\n") {
		t.Fatalf("log lines lost or sink not restored: %q", got)
	}
	if !strings.Contains(got, "2/2 seg") {
		t.Fatalf("segment bar not rendered: %q", got)
	}
}

func TestRemuxSpinnerShowsOutcome(t *testing.T) {
	for _, tc := range []struct {
		name string
		done bool
		want string
	}{{"done", true, "✓"}, {"aborted", false, "✗"}} {
		t.Run(tc.name, func(t *testing.T) {
			var out syncBuf
			r := newBarMode(&out, true)
			r.RemuxStart()
			if tc.done {
				r.RemuxDone()
			}
			r.Close()
			if got := out.b.String(); !strings.Contains(got, "remuxing "+tc.want) {
				t.Fatalf("remux line lacks %q: %q", tc.want, got)
			}
		})
	}
}

func countType(evs []map[string]any, typ string) int {
	n := 0
	for _, e := range evs {
		if e["type"] == typ {
			n++
		}
	}
	return n
}

func TestJSONFinalProgressNotRepeatedAfterTick(t *testing.T) {
	var out syncBuf
	r := newJSON(&out)
	r.every = 5 * time.Millisecond
	r.Start(Start{Kind: "hls", TotalBytes: Unknown, TotalSegments: 1})
	tr := r.Track("video", Unknown, 1)
	tr.AddBytes(7)
	tr.SegmentDone()
	time.Sleep(40 * time.Millisecond) // ticks already report the final counters
	tr.Finish()
	time.Sleep(40 * time.Millisecond) // finished tracks stay quiet, as during remux
	before := countType(out.lines(), "progress")
	r.Done([]string{"v.ts"})
	if after := countType(out.lines(), "progress"); after != before {
		t.Fatalf("Done repeated the final progress: %d -> %d", before, after)
	}
}

func TestJSONFinalProgressOnceWithoutTick(t *testing.T) {
	var out syncBuf
	r := newJSON(&out)
	r.Start(Start{Kind: "hls", TotalBytes: Unknown, TotalSegments: 1})
	tr := r.Track("video", Unknown, 1)
	tr.AddBytes(7)
	tr.SegmentDone()
	tr.Finish()
	r.Done([]string{"v.ts"})
	if n := countType(out.lines(), "progress"); n != 1 {
		t.Fatalf("progress events = %d, want 1", n)
	}
}
