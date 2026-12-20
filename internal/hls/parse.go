package hls

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Eyevinn/hls-m3u8/m3u8"

	"github.com/u1aryz/grabz/internal/httpx"
)

// Load fetches and parses the playlist at rawURL. Relative URIs resolve against the
// URL the server finally answered from, after redirects, while a media playlist keeps
// rawURL so live reloads follow redirects again when edge tokens expire.
func Load(ctx context.Context, c *httpx.Client, rawURL string) (Parsed, error) {
	var body []byte
	final := rawURL
	err := c.Fetch(ctx, rawURL, nil, func(resp *http.Response) error {
		var err error
		body, err = readAll(resp)
		final = resp.Request.URL.String()
		return err
	})
	if err != nil {
		return Parsed{}, err
	}
	p, err := Parse(body, final)
	if err == nil && p.Media != nil {
		p.Media.URL = rawURL
	}
	return p, err
}

// LoadMedia is Load for a URL that must be a media playlist.
func LoadMedia(ctx context.Context, c *httpx.Client, rawURL string) (*Media, error) {
	p, err := Load(ctx, c, rawURL)
	if err != nil {
		return nil, err
	}
	if p.Media == nil {
		return nil, fmt.Errorf("%s is a multivariant playlist, want a media playlist", rawURL)
	}
	return p.Media, nil
}

// Parse parses a master or media playlist body fetched from baseURL.
func Parse(body []byte, baseURL string) (Parsed, error) {
	base, err := url.Parse(baseURL)
	if err != nil {
		return Parsed{}, err
	}
	if !bytes.HasPrefix(bytes.TrimPrefix(body, []byte("\xef\xbb\xbf")), []byte("#EXTM3U")) {
		return Parsed{}, errors.New("not an HLS playlist (missing #EXTM3U)")
	}
	pl, kind, err := m3u8.DecodeFrom(bytes.NewReader(body), false)
	if err != nil {
		return Parsed{}, fmt.Errorf("parse playlist %s: %w", baseURL, err)
	}
	switch p := pl.(type) {
	case *m3u8.MasterPlaylist:
		m, err := convertMaster(p, base)
		return Parsed{Master: m}, err
	case *m3u8.MediaPlaylist:
		m, err := convertMedia(p, base)
		return Parsed{Media: m}, err
	}
	return Parsed{}, fmt.Errorf("unsupported playlist type %v", kind)
}

func resolve(base *url.URL, ref string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(ref))
	if err != nil {
		return "", fmt.Errorf("invalid URI %q: %w", ref, err)
	}
	return base.ResolveReference(u).String(), nil
}

func convertMaster(p *m3u8.MasterPlaylist, base *url.URL) (*Master, error) {
	m := &Master{}
	for _, v := range p.Variants {
		if v == nil || v.Iframe {
			continue
		}
		u, err := resolve(base, v.URI)
		if err != nil {
			return nil, err
		}
		out := Variant{URL: u, Bandwidth: int(v.Bandwidth), Codecs: v.Codecs, FrameRate: v.FrameRate, AudioGroup: v.Audio}
		out.Width, out.Height = parseResolution(v.Resolution)
		for _, a := range v.Alternatives {
			if a == nil || !strings.EqualFold(a.Type, "AUDIO") || a.GroupId != v.Audio {
				continue
			}
			var au string
			if a.URI != "" {
				var err error
				if au, err = resolve(base, a.URI); err != nil {
					return nil, err
				}
			}
			out.Audio = append(out.Audio, Rendition{
				Type: "AUDIO", GroupID: a.GroupId, Name: a.Name, Language: a.Language, URL: au,
				Default: a.Default, Autoselect: a.Autoselect,
			})
		}
		m.Variants = append(m.Variants, out)
	}
	return m, nil
}

func parseResolution(s string) (w, h int) {
	ws, hs, ok := strings.Cut(strings.ToLower(s), "x")
	if !ok {
		return 0, 0
	}
	w, _ = strconv.Atoi(ws)
	h, _ = strconv.Atoi(hs)
	return w, h
}

var fmp4SegmentExts = []string{".mp4", ".m4s", ".m4a", ".m4v", ".cmfv", ".cmfa", ".cmft"}

func convertMedia(p *m3u8.MediaPlaylist, base *url.URL) (*Media, error) {
	m := &Media{
		URL:            base.String(),
		TargetDuration: time.Duration(p.TargetDuration) * time.Second, //nolint:gosec // seconds, far below the int64 range
		Live:           !p.Closed,
	}
	mp := p.Map
	var curInit *Init
	initDirty := mp != nil
	var keys []m3u8.Key
	var key *Key
	var keyDirty bool
	for _, s := range p.Segments {
		if s == nil {
			continue
		}
		if len(s.Keys) > 0 {
			keys, keyDirty = s.Keys, true
		}
		if s.Map != nil {
			mp, initDirty = s.Map, true
		}
		if keyDirty {
			var err error
			if key, err = convertKey(keys, base); err != nil {
				return nil, err
			}
			keyDirty = false
		}
		if initDirty {
			var err error
			if curInit, err = convertInit(mp, base, key, s.SeqId); err != nil {
				return nil, err
			}
			initDirty = false
		}
		if s.Gap {
			m.Gaps = append(m.Gaps, s.SeqId)
			continue
		}
		u, err := resolve(base, s.URI)
		if err != nil {
			return nil, err
		}
		seg := Segment{URL: u, Key: key, Init: curInit, Seq: s.SeqId}
		if s.Limit > 0 {
			seg.Range = &ByteRange{Offset: s.Offset, Length: s.Limit}
		}
		m.Segments = append(m.Segments, seg)
	}
	m.Container = detectContainer(m.Segments)
	return m, nil
}

func detectContainer(segs []Segment) Container {
	if len(segs) == 0 {
		return ContainerTS
	}
	if segs[0].Init != nil {
		return ContainerFMP4
	}
	u, err := url.Parse(segs[0].URL)
	if err == nil && slices.Contains(fmp4SegmentExts, strings.ToLower(path.Ext(u.Path))) {
		return ContainerFMP4
	}
	return ContainerTS
}

func convertInit(mp *m3u8.Map, base *url.URL, key *Key, seq uint64) (*Init, error) {
	if mp == nil {
		return nil, nil
	}
	u, err := resolve(base, mp.URI)
	if err != nil {
		return nil, err
	}
	in := &Init{URL: u, Key: key, Seq: seq}
	if mp.Limit > 0 {
		in.Range = &ByteRange{Offset: mp.Offset, Length: mp.Limit}
	}
	return in, nil
}

// convertKey picks the usable key from the EXT-X-KEY tags in effect. It returns nil for
// clear segments and an *UnsupportedError for DRM or SAMPLE-AES.
func convertKey(keys []m3u8.Key, base *url.URL) (*Key, error) {
	var chosen *m3u8.Key
	for i, k := range keys {
		if kf := k.Keyformat; (kf == "" || strings.EqualFold(kf, "identity")) && chosen == nil {
			chosen = &keys[i]
		}
	}
	if chosen == nil {
		for _, k := range keys {
			if !strings.EqualFold(k.Method, "NONE") {
				return nil, &UnsupportedError{Reason: fmt.Sprintf("KEYFORMAT %q (DRM) is not supported", k.Keyformat)}
			}
		}
		return nil, nil
	}
	switch strings.ToUpper(chosen.Method) {
	case "NONE", "":
		return nil, nil
	case "AES-128":
	default:
		return nil, &UnsupportedError{Reason: fmt.Sprintf("encryption METHOD=%s is not supported", chosen.Method)}
	}
	if chosen.URI == "" {
		return nil, errors.New("EXT-X-KEY METHOD=AES-128 without URI")
	}
	u, err := resolve(base, chosen.URI)
	if err != nil {
		return nil, err
	}
	k := &Key{URL: u}
	if chosen.IV != "" {
		if k.IV, err = parseIV(chosen.IV); err != nil {
			return nil, err
		}
	}
	return k, nil
}

func parseIV(s string) (*[16]byte, error) {
	h := strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	if len(h) > 32 {
		return nil, fmt.Errorf("invalid IV %q: longer than 128 bits", s)
	}
	h = strings.Repeat("0", 32-len(h)) + h
	b, err := hex.DecodeString(h)
	if err != nil {
		return nil, fmt.Errorf("invalid IV %q: %w", s, err)
	}
	var iv [16]byte
	copy(iv[:], b)
	return &iv, nil
}
