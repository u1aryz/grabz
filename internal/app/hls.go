package app

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"

	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/outfile"
	"github.com/u1aryz/grabz/internal/progress"
)

// hlsTrack is one media playlist downloaded to a raw file: the video, or a separate audio rendition.
type hlsTrack struct {
	name   string
	media  *hls.Media
	target *outfile.Target
	track  progress.Track
	// written counts the segments a live recording saved.
	written int
}

func (s *session) downloadHLS(ctx context.Context) error {
	opts := s.opts
	pl, err := hls.Load(ctx, s.client, opts.URL)
	if err != nil {
		return err
	}
	if opts.List {
		return listVariants(s.stdout, opts, pl)
	}
	tracks, err := s.loadTracks(ctx, pl)
	if err != nil {
		return err
	}
	video := tracks[0]
	live := slices.ContainsFunc(tracks, func(t *hlsTrack) bool { return t.media.Live })
	for _, t := range tracks {
		if len(t.media.Segments) == 0 {
			return Usagef("playlist %s has no downloadable segments", t.media.URL)
		}
	}

	final := s.finalPath(video.media.Container.DefaultExt())
	if ext := filepath.Ext(final); !opts.Remux && !video.media.Container.CompatibleExt(ext) {
		return Usagef("output extension %q does not match the %s stream; use %s, or add --remux to convert",
			ext, video.media.Container, video.media.Container.DefaultExt())
	}
	if err := s.planTargets(final, tracks); err != nil {
		return err
	}
	for _, t := range tracks {
		defer t.target.Cleanup()
	}

	start := progress.Start{
		URL: opts.URL, Kind: KindHLS.String(), Live: live, Outputs: []string{final},
		TotalBytes: progress.Unknown, TotalSegments: progress.Unknown,
	}
	if !live {
		start.TotalSegments = 0
		for _, t := range tracks {
			start.TotalSegments += len(t.media.Segments)
		}
	}
	if !opts.Remux {
		start.Outputs = start.Outputs[:0]
		for _, t := range tracks {
			start.Outputs = append(start.Outputs, t.target.Final)
		}
		if len(tracks) > 1 {
			s.rep.Warn(fmt.Sprintf("the stream has a separate audio track; saving video and audio as %s and %s (use --remux to merge them)",
				start.Outputs[0], start.Outputs[1]))
		}
	}
	s.rep.Start(start)

	lost, err := s.fetchTracks(ctx, tracks, live)
	if err != nil {
		return err
	}
	raws := make([]*outfile.Target, len(tracks))
	for i, t := range tracks {
		raws[i] = t.target
	}
	// A live recording ends on SIGINT, which must not stop the finishing remux.
	if live {
		ctx = context.WithoutCancel(ctx)
	}
	if err := s.commit(ctx, final, raws); err != nil {
		return err
	}
	return lost
}

// loadTracks resolves a playlist into the video track and, when the chosen variant
// has a separate audio rendition, the audio track.
func (s *session) loadTracks(ctx context.Context, pl hls.Parsed) ([]*hlsTrack, error) {
	opts := s.opts
	media := pl.Media
	var rend *hls.Rendition
	if pl.Master != nil {
		i, err := pl.Master.Select(opts.Quality)
		if err != nil {
			return nil, err
		}
		v := pl.Master.Variants[i]
		slog.Debug("selected variant", "url", v.URL, "bandwidth", v.Bandwidth, "height", v.Height)
		if media, err = hls.LoadMedia(ctx, s.client, v.URL); err != nil {
			return nil, err
		}
		if rend = hls.PickAudio(v.Audio, opts.AudioLang); rend != nil {
			slog.Debug("selected audio rendition", "name", rend.Name, "language", rend.Language, "url", rend.URL)
		}
		if opts.AudioLang != "" && (rend == nil || !rend.MatchesLang(opts.AudioLang)) {
			s.rep.Warn(fmt.Sprintf("no audio rendition for language %q; using the stream's default audio", opts.AudioLang))
		}
	}
	tracks := []*hlsTrack{{name: "video", media: media}}
	if rend != nil {
		audio, err := hls.LoadMedia(ctx, s.client, rend.URL)
		if err != nil {
			return nil, err
		}
		tracks = append(tracks, &hlsTrack{name: "audio", media: audio})
	}
	return tracks, nil
}

// planTargets creates the raw output file of each track. With --remux the raw files are
// scratch files next to final; otherwise the video is final and the audio is
// <name>.audio<ext>, named after its own container.
func (s *session) planTargets(final string, tracks []*hlsTrack) error {
	var err error
	if tracks[0].target, err = outfile.New(final, s.opts.Force); err != nil {
		return err
	}
	if len(tracks) < 2 {
		return nil
	}
	audio := tracks[1]
	if s.opts.Remux {
		audio.target = outfile.Scratch(final + ".audio.part")
		return nil
	}
	audioFinal := strings.TrimSuffix(final, filepath.Ext(final)) + ".audio" + audio.media.AudioExt()
	if audio.target, err = outfile.New(audioFinal, s.opts.Force); err != nil {
		tracks[0].target.Cleanup()
		return err
	}
	return nil
}
