package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/u1aryz/grabz/internal/direct"
	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/outfile"
	"github.com/u1aryz/grabz/internal/progress"
	"github.com/u1aryz/grabz/internal/remux"
)

// ErrInterrupted is returned when the user interrupts a download.
var ErrInterrupted = fmt.Errorf("interrupted: %w", context.Canceled)

// Run downloads opts.URL. SIGINT or SIGTERM cancels the download and removes temp files,
// except for a live HLS recording and an unknown-size direct download with data: those
// are saved. A second signal stops saving them too and keeps the raw recording.
func Run(ctx context.Context, opts Options, stdout, stderr io.Writer) error {
	finish, stopFinish := context.WithCancel(ctx)
	defer stopFinish()
	ctx, interrupt := context.WithCancel(finish)
	defer interrupt()
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go func() {
		for _, cancel := range []context.CancelFunc{interrupt, stopFinish} {
			select {
			case <-sigs:
				cancel()
			case <-finish.Done():
				return
			}
		}
	}()

	rep := progress.New(opts.Progress, stdout, stderr)
	defer rep.Close()

	err := run(ctx, finish, opts, rep, stdout)
	if errors.Is(err, context.Canceled) {
		err = ErrInterrupted
	}
	if err != nil {
		_, kind := Classify(err)
		rep.Fail(kind, err.Error())
	}
	return err
}

// session carries what the steps of one download share.
type session struct {
	opts   Options
	client *httpx.Client
	rep    progress.Reporter
	stdout io.Writer
	// ffmpeg is the located executable, set only with --remux.
	ffmpeg string
	// finish is cancelled by a second signal; a recording is saved under it.
	finish context.Context
}

func run(ctx, finish context.Context, opts Options, rep progress.Reporter, stdout io.Writer) error {
	s := &session{opts: opts, rep: rep, stdout: stdout, finish: finish}
	if opts.Remux && !opts.List {
		if ext := filepath.Ext(opts.Output); opts.Output != "" && (ext == "" || ext == ".") {
			return Usagef("--remux needs an extension on -o %q to pick the container (for example .mp4 or .mkv)", opts.Output)
		}
		var err error
		if s.ffmpeg, err = remux.Locate(opts.FFmpeg); err != nil {
			return err
		}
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
	s.client = client

	kind := opts.Type
	if kind == KindAuto && hasPlaylistExt(opts.URL) {
		kind = KindHLS
	}
	var info direct.Info
	probed := false
	if kind != KindHLS && (opts.List || kind == KindAuto || opts.Concurrency > 1 || opts.Output == "") {
		var err error
		if info, err = direct.Probe(ctx, client, opts.URL); err != nil {
			return err
		}
		probed = true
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
		return s.downloadHLS(ctx)
	}
	if opts.List {
		return Usagef("--list needs an HLS playlist, but %s is not one", opts.URL)
	}
	return s.downloadDirect(ctx, info, probed)
}

func (s *session) downloadDirect(ctx context.Context, info direct.Info, probed bool) error {
	opts, rep := s.opts, s.rep
	final := s.finalPath(outfile.DirectExt(opts.URL, info.ContentType))
	target, err := outfile.New(final, opts.Force)
	if err != nil {
		return err
	}
	defer target.Cleanup()

	f, err := target.Create()
	if err != nil {
		return err
	}
	startProgress := func(size int64) progress.Track {
		rep.Start(progress.Start{
			URL: opts.URL, Kind: KindDirect.String(), Outputs: []string{target.Final},
			TotalBytes: size, TotalSegments: progress.Unknown,
		})
		return rep.Track("", size, progress.Unknown)
	}

	var (
		n           int64
		unknownSize bool
		track       progress.Track
	)
	if probed {
		concurrency := opts.Concurrency
		if !info.Ranged && concurrency > 1 {
			rep.Warn("server does not support Range requests; downloading with a single connection")
			concurrency = 1
		}
		track = startProgress(info.Size)
		unknownSize = info.Size == progress.Unknown
		n, err = direct.Download(ctx, s.client, opts.URL, info, f, direct.Options{Concurrency: concurrency, Track: track})
	} else {
		n, unknownSize, err = direct.Stream(ctx, s.client, opts.URL, f, func(size int64) progress.Track {
			track = startProgress(size)
			return track
		})
	}
	var lost error
	if err != nil && n > 0 {
		lost, err = err, nil
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if !unknownSize && ctx.Err() != nil {
		return ctx.Err()
	}
	saving := lost != nil || (unknownSize && ctx.Err() != nil)
	switch {
	case lost != nil:
		rep.Warn(fmt.Sprintf("the stream broke (%v); saving the %d bytes downloaded so far", lost, n))
	case saving && n == 0:
		return ctx.Err()
	case saving:
		rep.Warn(fmt.Sprintf("interrupted; saving the %d bytes downloaded so far", n))
	}
	if track != nil {
		track.Finish()
	}
	if err := s.commit(ctx, final, []*outfile.Target{target}, saving); err != nil {
		return err
	}
	return lost
}

// finalPath returns the user's -o path, or the default name. With --remux the container
// comes from the -o extension and defaults to .mp4; otherwise ext is the default
// extension of the download written as-is.
func (s *session) finalPath(ext string) string {
	if s.opts.Output != "" {
		return s.opts.Output
	}
	stem := outfile.DefaultStem(s.opts.URL, time.Now())
	if s.opts.Remux {
		return stem + ".mp4"
	}
	return stem + ext
}

// commit turns the downloaded raw files into the outputs: with --remux it merges them
// into final, otherwise it renames each into place. It then reports completion.
//
// A recording (a live stream, or an unknown-size download saved on SIGINT or after it
// broke) cannot be fetched again: a signal stops its remux (a second signal when the
// first one started saving it), and a failed or stopped remux keeps its raw files.
func (s *session) commit(ctx context.Context, final string, raws []*outfile.Target, recording bool) error {
	if recording && ctx.Err() != nil {
		ctx = s.finish
	}
	outputs := make([]string, 0, len(raws))
	if s.opts.Remux {
		parts := make([]string, len(raws))
		for i, t := range raws {
			parts[i] = t.Part
		}
		s.rep.RemuxStart()
		if err := remux.Run(ctx, s.ffmpeg, parts, final); err != nil {
			if recording {
				for _, t := range raws {
					t.Keep()
				}
				what := "remux failed"
				if errors.Is(err, context.Canceled) {
					what = "remux stopped"
				}
				s.rep.Warn(what + "; keeping the raw recording as " + strings.Join(parts, " and "))
			}
			return err
		}
		s.rep.RemuxDone()
		outputs = append(outputs, final)
	} else {
		for _, t := range raws {
			if err := t.Commit(); err != nil {
				return err
			}
			outputs = append(outputs, t.Final)
		}
	}
	for _, o := range outputs {
		slog.Info("saved", "path", o)
	}
	s.rep.Done(outputs)
	return nil
}

func hasPlaylistExt(rawURL string) bool {
	u, err := url.Parse(rawURL)
	return err == nil && strings.EqualFold(path.Ext(u.Path), ".m3u8")
}

var playlistContentTypes = []string{"application/vnd.apple.mpegurl", "application/x-mpegurl", "audio/mpegurl"}

const (
	playlistMagic = "#EXTM3U"
	utf8BOM       = "\xef\xbb\xbf"
)

// detectHLS applies the Content-Type and #EXTM3U rules after the URL extension rule.
// #EXTM3U may follow a UTF-8 BOM.
func detectHLS(ctx context.Context, c *httpx.Client, rawURL string, info direct.Info) (bool, error) {
	ct := strings.ToLower(strings.TrimSpace(strings.SplitN(info.ContentType, ";", 2)[0]))
	for _, t := range playlistContentTypes {
		if ct == t {
			return true, nil
		}
	}
	head := string(info.Head)
	// A ranged probe reads one byte, too few to tell; fetch more if it may start a playlist.
	if info.Ranged && head != "" && !isPlaylist(head) &&
		(strings.HasPrefix(playlistMagic, head) || strings.HasPrefix(utf8BOM+playlistMagic, head)) {
		full, err := sniff(ctx, c, rawURL)
		if err != nil {
			return false, err
		}
		head = string(full)
	}
	return isPlaylist(head), nil
}

func isPlaylist(head string) bool {
	return strings.HasPrefix(strings.TrimPrefix(head, utf8BOM), playlistMagic)
}

// sniff fetches the first bytes of url without a Range header.
func sniff(ctx context.Context, c *httpx.Client, rawURL string) ([]byte, error) {
	var head []byte
	err := c.Fetch(ctx, rawURL, nil, func(resp *http.Response) error {
		b, err := io.ReadAll(io.LimitReader(resp.Body, int64(len(utf8BOM+playlistMagic))))
		head = b
		return err
	})
	return head, err
}
