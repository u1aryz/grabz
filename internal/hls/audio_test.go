package hls

import "testing"

func TestPickAudio(t *testing.T) {
	en := Rendition{Name: "en", Language: "en-US"}
	enGB := Rendition{Name: "en-gb", Language: "en-GB"}
	ja := Rendition{Name: "ja", Language: "ja", Autoselect: true}
	fr := Rendition{Name: "fr", Language: "fr", Default: true, Autoselect: true}
	for _, tc := range []struct {
		name string
		rs   []Rendition
		lang string
		want string
	}{
		{"language wins over default", []Rendition{en, ja, fr}, "ja", "ja"},
		{"language ignores case and region", []Rendition{ja, en, fr}, "EN", "en"},
		{"exact region wins over earlier primary match", []Rendition{en, enGB}, "en-GB", "en-gb"},
		{"region request matches primary", []Rendition{ja, en}, "en-GB", "en"},
		{"default without language", []Rendition{en, ja, fr}, "", "fr"},
		{"unknown language falls back to default", []Rendition{en, ja, fr}, "de", "fr"},
		{"autoselect when no default", []Rendition{en, ja}, "", "ja"},
		{"first as last resort", []Rendition{en, {Name: "x"}}, "", "en"},
	} {
		if got := PickAudio(tc.rs, tc.lang); got == nil || got.Name != tc.want {
			t.Errorf("%s: got %+v, want %s", tc.name, got, tc.want)
		}
	}
	if PickAudio(nil, "en") != nil {
		t.Error("no renditions must give nil")
	}
}

func TestAudioExt(t *testing.T) {
	seg := func(u string) []Segment { return []Segment{{URL: u}} }
	for _, tc := range []struct {
		name string
		m    Media
		want string
	}{
		{"fMP4", Media{Container: ContainerFMP4, Segments: seg("http://h/a.m4s")}, ".m4a"},
		{"ts", Media{Segments: seg("http://h/a.ts?x=1")}, ".ts"},
		{"packed aac", Media{Segments: seg("http://h/a0.AAC")}, ".aac"},
		{"mp3", Media{Segments: seg("http://h/a0.mp3")}, ".mp3"},
		{"no segments", Media{}, ".ts"},
	} {
		if got := tc.m.AudioExt(); got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.name, got, tc.want)
		}
	}
}
