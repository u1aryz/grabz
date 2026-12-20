package hls

import (
	"net/url"
	"path"
	"slices"
	"strings"
)

// PickAudio chooses the audio rendition: the one matching lang, else DEFAULT=YES, else
// AUTOSELECT=YES, else the first. It returns nil when rs is empty.
func PickAudio(rs []Rendition, lang string) *Rendition {
	if len(rs) == 0 {
		return nil
	}
	pick := func(match func(Rendition) bool) *Rendition {
		if i := slices.IndexFunc(rs, match); i >= 0 {
			return &rs[i]
		}
		return nil
	}
	if lang != "" {
		if r := pick(func(r Rendition) bool { return strings.EqualFold(r.Language, lang) }); r != nil {
			return r
		}
		if r := pick(func(r Rendition) bool { return r.MatchesLang(lang) }); r != nil {
			return r
		}
	}
	for _, match := range []func(Rendition) bool{
		func(r Rendition) bool { return r.Default },
		func(r Rendition) bool { return r.Autoselect },
	} {
		if r := pick(match); r != nil {
			return r
		}
	}
	return &rs[0]
}

// MatchesLang reports whether the rendition's LANGUAGE is lang, ignoring case and
// region: "en" matches "en-US".
func (r Rendition) MatchesLang(lang string) bool {
	primary := func(s string) string { return strings.ToLower(strings.SplitN(s, "-", 2)[0]) }
	return r.Language != "" && (strings.EqualFold(r.Language, lang) || primary(r.Language) == primary(lang))
}

var packedAudioExts = []string{".aac", ".mp3", ".ac3", ".eac3"}

// AudioExt is the extension for an audio-only track written without remuxing: fMP4 is
// .m4a, packed audio (ADTS AAC, MP3, AC-3) keeps its own extension, anything else is MPEG-TS.
func (m *Media) AudioExt() string {
	if m.Container == ContainerFMP4 {
		return ".m4a"
	}
	if len(m.Segments) > 0 {
		if u, err := url.Parse(m.Segments[0].URL); err == nil {
			if ext := strings.ToLower(path.Ext(u.Path)); slices.Contains(packedAudioExts, ext) {
				return ext
			}
		}
	}
	return ".ts"
}
