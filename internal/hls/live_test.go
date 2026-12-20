package hls

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const liveTarget = 6 * time.Second

func liveSegServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/s"), ".ts"))
		_, _ = w.Write(segData(i, 10))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// window builds a playlist load holding sequence numbers from..to inclusive.
func window(base string, from, to int, live bool) *Media {
	m := &Media{TargetDuration: liveTarget, Live: live}
	for i := from; i <= to; i++ {
		m.Segments = append(m.Segments, Segment{URL: fmt.Sprintf("%s/s%d.ts", base, i), Seq: uint64(i)})
	}
	return m
}

func seqData(seqs ...int) []byte {
	var b []byte
	for _, i := range seqs {
		b = append(b, segData(i, 10)...)
	}
	return b
}

// recordLoads feeds loads[0] to Record and the rest through Reload, recording waits and warnings.
func recordLoads(t *testing.T, loads []*Media) (out []byte, waits []time.Duration, warns []string, n int, err error) {
	t.Helper()
	next := 1
	var buf bytes.Buffer
	n, err = Record(t.Context(), testClient(), loads[0], &buf, LiveOptions{
		Limiter: NewLimiter(1),
		Track:   &countTrack{},
		Warn:    func(s string) { warns = append(warns, s) },
		Reload: func(context.Context) (*Media, error) {
			m := loads[next]
			next++
			return m, nil
		},
		Wait: func(_ context.Context, d time.Duration) error {
			waits = append(waits, d)
			return nil
		},
	})
	return buf.Bytes(), waits, warns, n, err
}

func TestRecordDedupesOverlappingWindowsAndHalvesWaitWhenUnchanged(t *testing.T) {
	base := liveSegServer(t).URL
	out, waits, warns, n, err := recordLoads(t, []*Media{
		window(base, 0, 2, true),
		window(base, 0, 2, true), // nothing new
		window(base, 1, 3, true), // 1-2 already downloaded
		window(base, 2, 4, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, seqData(0, 1, 2, 3, 4)) || n != 5 {
		t.Fatalf("n=%d out=%q, want segments 0-4 once each", n, out)
	}
	if want := []time.Duration{liveTarget, liveTarget / 2, liveTarget}; !slices.Equal(waits, want) {
		t.Fatalf("waits = %v, want %v", waits, want)
	}
	if len(warns) != 0 {
		t.Fatalf("unexpected warnings %v", warns)
	}
}

func TestRecordWarnsWhenSegmentsFellOutOfTheWindow(t *testing.T) {
	base := liveSegServer(t).URL
	out, _, warns, n, err := recordLoads(t, []*Media{
		window(base, 0, 1, true),
		window(base, 5, 6, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, seqData(0, 1, 5, 6)) || n != 4 {
		t.Fatalf("n=%d out=%q", n, out)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "3 segment") {
		t.Fatalf("warnings = %v, want one about 3 segments", warns)
	}
}

func TestRecordFollowsARestartedMediaSequence(t *testing.T) {
	base := liveSegServer(t).URL
	out, _, warns, n, err := recordLoads(t, []*Media{
		window(base, 100, 102, true),
		window(base, 0, 2, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, seqData(100, 101, 102, 0, 1, 2)) || n != 6 {
		t.Fatalf("n=%d out=%q, want 100-102 then the restarted 0-2", n, out)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "restarted") {
		t.Fatalf("warnings = %v, want one about the restart", warns)
	}
}

func TestRecordSkipsAPlaylistOneLoadStale(t *testing.T) {
	base := liveSegServer(t).URL
	out, _, warns, n, err := recordLoads(t, []*Media{
		window(base, 5, 5, true),
		window(base, 4, 4, true), // a cached copy of the load before
		window(base, 6, 6, false),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, seqData(5, 6)) || n != 2 || len(warns) != 0 {
		t.Fatalf("n=%d out=%q warnings=%v, want 5 and 6 with no warning", n, out, warns)
	}
}

func TestRecordStopsCleanlyWhenContextEnds(t *testing.T) {
	base := liveSegServer(t).URL
	ctx, cancel := context.WithCancel(t.Context())
	var buf bytes.Buffer
	n, err := Record(ctx, testClient(), window(base, 0, 1, true), &buf, LiveOptions{
		Limiter: NewLimiter(1), Track: &countTrack{},
		Wait: func(ctx context.Context, _ time.Duration) error {
			cancel()
			return ctx.Err()
		},
	})
	if err != nil || n != 2 || !bytes.Equal(buf.Bytes(), seqData(0, 1)) {
		t.Fatalf("n=%d err=%v out=%q", n, err, buf.Bytes())
	}
}

func TestRecordReturnsReloadError(t *testing.T) {
	base := liveSegServer(t).URL
	boom := errors.New("boom")
	n, err := Record(t.Context(), testClient(), window(base, 0, 0, true), &bytes.Buffer{}, LiveOptions{
		Limiter: NewLimiter(1), Track: &countTrack{},
		Reload: func(context.Context) (*Media, error) { return nil, boom },
		Wait:   func(context.Context, time.Duration) error { return nil },
	})
	if !errors.Is(err, boom) || n != 1 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestRecordWritesChangedInitOnce(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.TrimPrefix(r.URL.Path, "/") + "|"))
	}))
	defer srv.Close()
	mk := func(init string, seqs ...int) *Media {
		in := &Init{URL: srv.URL + "/" + init}
		m := &Media{Live: true, TargetDuration: liveTarget}
		for _, s := range seqs {
			m.Segments = append(m.Segments, Segment{URL: fmt.Sprintf("%s/seg%d", srv.URL, s), Seq: uint64(s), Init: in})
		}
		return m
	}
	last := mk("initB", 2)
	last.Live = false
	var buf bytes.Buffer
	_, err := Record(t.Context(), testClient(), mk("initA", 0, 1), &buf, LiveOptions{
		Limiter: NewLimiter(1), Track: &countTrack{},
		Reload: func(context.Context) (*Media, error) { return last, nil },
		Wait:   func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := buf.String(), "initA|seg0|seg1|initB|seg2|"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestRecordDropsAnImageThatDisguisesATSSegment(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i, _ := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/s"), ".ts"))
		_, _ = w.Write(slices.Concat(bmp1x1(), fakeTS(byte(i+1))))
	}))
	defer srv.Close()
	out, _, _, _, err := recordLoads(t, []*Media{window(srv.URL, 0, 2, false)})
	if err != nil {
		t.Fatal(err)
	}
	if want := slices.Concat(fakeTS(1), fakeTS(2), fakeTS(3)); !bytes.Equal(out, want) {
		t.Fatalf("got %d bytes starting % x, want the %d TS bytes", len(out), out[:min(8, len(out))], len(want))
	}
}

func TestLiveCursor(t *testing.T) {
	var c liveCursor
	fresh, lost, _ := c.fresh([]Segment{{Seq: 10}, {Seq: 11}}, nil)
	if len(fresh) != 2 || lost != 0 {
		t.Fatalf("first load: %v %d", fresh, lost)
	}
	c.advance(10)
	c.advance(11)
	fresh, lost, _ = c.fresh([]Segment{{Seq: 11}, {Seq: 12}}, nil)
	if len(fresh) != 1 || fresh[0].Seq != 12 || lost != 0 {
		t.Fatalf("overlap: %v %d", fresh, lost)
	}
	if fresh, lost, _ = c.fresh([]Segment{{Seq: 15}}, nil); len(fresh) != 1 || lost != 3 {
		t.Fatalf("jump: %v %d", fresh, lost)
	}
}

func TestPollInterval(t *testing.T) {
	if pollInterval(4*time.Second, true) != 4*time.Second || pollInterval(4*time.Second, false) != 2*time.Second {
		t.Error("target / half-target")
	}
	if pollInterval(0, true) != defaultTargetDuration {
		t.Error("default target")
	}
}

// gapPlaylist parses a live playlist starting at sequence first; a "-" entry is an
// EXT-X-GAP segment.
func gapPlaylist(t *testing.T, base string, first int, entries string, ended bool) *Media {
	t.Helper()
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-TARGETDURATION:6\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
	for i, e := range strings.Fields(entries) {
		if e == "-" {
			b.WriteString("#EXT-X-GAP\n")
		}
		fmt.Fprintf(&b, "#EXTINF:6,\ns%d.ts\n", first+i)
	}
	if ended {
		b.WriteString("#EXT-X-ENDLIST\n")
	}
	p, err := Parse([]byte(b.String()), base+"/live.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	return p.Media
}

func TestRecordDoesNotCountGapSegmentsAsLost(t *testing.T) {
	base := liveSegServer(t).URL
	out, _, warns, n, err := recordLoads(t, []*Media{
		gapPlaylist(t, base, 0, "s -", false), // gap at the end of the window
		gapPlaylist(t, base, 2, "- s", false), // gap at the start of the window
		gapPlaylist(t, base, 4, "s", true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, seqData(0, 3, 4)) || n != 3 || len(warns) != 0 {
		t.Fatalf("n=%d out=%q warnings=%v, want 0, 3 and 4 with no warning", n, out, warns)
	}
}

func TestRecordDoesNotTakeTrailingGapsForARestart(t *testing.T) {
	base := liveSegServer(t).URL
	out, _, warns, n, err := recordLoads(t, []*Media{
		gapPlaylist(t, base, 4, "s -", false),
		gapPlaylist(t, base, 4, "s - -", false),
		gapPlaylist(t, base, 4, "s - - -", true),
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, seqData(4)) || n != 1 || len(warns) != 0 {
		t.Fatalf("n=%d out=%q warnings=%v, want 4 once with no warning", n, out, warns)
	}
}

func TestRecordCountsOnlyRealSegmentsAsLost(t *testing.T) {
	base := liveSegServer(t).URL
	out, _, warns, n, err := recordLoads(t, []*Media{
		gapPlaylist(t, base, 0, "s s", false),
		gapPlaylist(t, base, 3, "- s", true), // 2 left the window, 3 is a gap
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, seqData(0, 1, 4)) || n != 3 {
		t.Fatalf("n=%d out=%q, want 0, 1 and 4", n, out)
	}
	if len(warns) != 1 || !strings.Contains(warns[0], "1 segment") {
		t.Fatalf("warnings = %v, want one about 1 segment", warns)
	}
}

func TestRecordReloadsOriginalURLAfterRedirect(t *testing.T) {
	var entryHits, edge1Hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/entry.m3u8":
			if entryHits.Add(1) == 1 {
				http.Redirect(w, r, "/edge1/live.m3u8", http.StatusFound)
			} else {
				http.Redirect(w, r, "/edge2/live.m3u8", http.StatusFound)
			}
		case "/edge1/live.m3u8":
			if edge1Hits.Add(1) > 1 {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1,\nseg0.ts\n"))
		case "/edge2/live.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n#EXTINF:1,\nseg0.ts\n#EXTINF:1,\nseg1.ts\n#EXT-X-ENDLIST\n"))
		case "/edge1/seg0.ts":
			_, _ = w.Write([]byte("S0"))
		case "/edge2/seg1.ts":
			_, _ = w.Write([]byte("S1"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := testClient()
	m, err := LoadMedia(t.Context(), c, srv.URL+"/entry.m3u8")
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	n, err := Record(t.Context(), c, m, &out, LiveOptions{
		Limiter: NewLimiter(1),
		Track:   &countTrack{},
		Wait:    func(context.Context, time.Duration) error { return nil },
	})
	if err != nil || n != 2 || out.String() != "S0S1" {
		t.Fatalf("n=%d out=%q err=%v", n, out.String(), err)
	}
}
