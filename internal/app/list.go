package app

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/u1aryz/grabz/internal/hls"
	"github.com/u1aryz/grabz/internal/progress"
)

type listedVariant struct {
	Index      int      `json:"index"`
	URL        string   `json:"url"`
	Bandwidth  int      `json:"bandwidth"`
	Width      *int     `json:"width"`
	Height     *int     `json:"height"`
	Codecs     *string  `json:"codecs"`
	FrameRate  *float64 `json:"frame_rate"`
	AudioGroup *string  `json:"audio_group"`
	Selected   bool     `json:"selected"`
}

type listEvent struct {
	Type     string          `json:"type"`
	Time     string          `json:"time"`
	URL      string          `json:"url"`
	Variants []listedVariant `json:"variants"`
}

func nonZero[T comparable](v T) *T {
	var zero T
	if v == zero {
		return nil
	}
	return &v
}

// listVariants prints the variants and marks the one --quality would download.
func listVariants(w io.Writer, opts Options, pl hls.Parsed) error {
	var vs []hls.Variant
	selected := -1
	if pl.Master != nil {
		vs = pl.Master.Variants
		if i, err := pl.Master.Select(opts.Quality); err == nil {
			selected = i
		}
	}
	if opts.Progress == progress.ModeJSON {
		ev := listEvent{Type: "list", Time: time.Now().Format(time.RFC3339), URL: opts.URL, Variants: []listedVariant{}}
		for i, v := range vs {
			ev.Variants = append(ev.Variants, listedVariant{
				Index: i, URL: v.URL, Bandwidth: v.Bandwidth, Width: nonZero(v.Width), Height: nonZero(v.Height),
				Codecs: nonZero(v.Codecs), FrameRate: nonZero(v.FrameRate), AudioGroup: nonZero(v.AudioGroup),
				Selected: i == selected,
			})
		}
		return json.NewEncoder(w).Encode(ev)
	}
	if pl.Master == nil {
		_, err := fmt.Fprintln(w, "media playlist (no variants to choose from)")
		return err
	}
	var rows strings.Builder
	rows.WriteString("\t#\tRESOLUTION\tBANDWIDTH\tCODECS\tURL\n")
	for i, v := range vs {
		mark, res := "", "-"
		if i == selected {
			mark = "*"
		}
		if v.Height > 0 {
			res = fmt.Sprintf("%dx%d", v.Width, v.Height)
		}
		fmt.Fprintf(&rows, "%s\t%d\t%s\t%d kbps\t%s\t%s\n", mark, i, res, v.Bandwidth/1000, orDash(v.Codecs), v.URL)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	if _, err := io.WriteString(tw, rows.String()); err != nil {
		return err
	}
	return tw.Flush()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
