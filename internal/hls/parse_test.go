package hls

import (
	"errors"
	"strings"
	"testing"
)

const masterPlaylist = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="en",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,URI="audio/en.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,CODECS="avc1.4d401e",AUDIO="aud"
low/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1280x720,AUDIO="aud"
mid/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=5000000,RESOLUTION=1920x1080
https://cdn.example/hi/index.m3u8
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=9000000,RESOLUTION=1920x1080,URI="iframe.m3u8"
`

func mustMaster(t *testing.T) *Master {
	t.Helper()
	p, err := Parse([]byte(masterPlaylist), "https://host.example/vod/master.m3u8?token=1")
	if err != nil || p.Master == nil {
		t.Fatalf("parse: %v", err)
	}
	return p.Master
}

func TestParseMaster(t *testing.T) {
	m := mustMaster(t)
	if len(m.Variants) != 3 {
		t.Fatalf("I-frame variant must be dropped, got %d variants", len(m.Variants))
	}
	if got := m.Variants[0].URL; got != "https://host.example/vod/low/index.m3u8" {
		t.Errorf("relative URI resolved to %q", got)
	}
	if got := m.Variants[2].URL; got != "https://cdn.example/hi/index.m3u8" {
		t.Errorf("absolute URI changed to %q", got)
	}
	v := m.Variants[0]
	if v.Bandwidth != 800000 || v.Width != 640 || v.Height != 360 || v.Codecs != "avc1.4d401e" {
		t.Errorf("variant: %+v", v)
	}
	if len(v.Audio) != 1 || v.Audio[0].URL != "https://host.example/vod/audio/en.m3u8" || !v.Audio[0].Default {
		t.Errorf("audio rendition: %+v", v.Audio)
	}
}

func TestParseMasterKeepsMuxedAudioRendition(t *testing.T) {
	body := "#EXTM3U\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"English\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"aud\",NAME=\"Japanese\",LANGUAGE=\"ja\",AUTOSELECT=YES,URI=\"audio/ja.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=640x360,AUDIO=\"aud\"\n" +
		"vid.m3u8\n"
	p, err := Parse([]byte(body), "https://host.example/vod/master.m3u8")
	if err != nil || p.Master == nil || len(p.Master.Variants) != 1 {
		t.Fatalf("parse: %+v %v", p, err)
	}
	rs := p.Master.Variants[0].Audio
	if len(rs) != 2 || rs[0].URL != "" || rs[1].URL != "https://host.example/vod/audio/ja.m3u8" {
		t.Fatalf("audio renditions = %+v", rs)
	}
	if r := PickAudio(rs, ""); r == nil || r.Language != "en" || r.URL != "" {
		t.Errorf("default audio = %+v, want muxed en", r)
	}
	if r := PickAudio(rs, "ja"); r == nil || r.URL != "https://host.example/vod/audio/ja.m3u8" {
		t.Errorf("ja audio = %+v", r)
	}
}

func TestSelect(t *testing.T) {
	m := mustMaster(t)
	tests := []struct {
		q    Quality
		want int
	}{
		{Quality{Kind: QualityBest}, 2},
		{Quality{Kind: QualityWorst}, 0},
		{Quality{Kind: QualityHeight, Height: 720}, 1},
		{Quality{Kind: QualityHeight, Height: 1000}, 1},
		{Quality{Kind: QualityHeight, Height: 4320}, 2},
		{Quality{Kind: QualityHeight, Height: 100}, 0},
	}
	for _, tt := range tests {
		if got, err := m.Select(tt.q); err != nil || got != tt.want {
			t.Errorf("%+v: got %d, %v; want %d", tt.q, got, err, tt.want)
		}
	}
	if _, err := (&Master{}).Select(Quality{}); err == nil {
		t.Error("empty master must fail")
	}
}

func TestSelectSkipsAudioOnlyWhenVideoVariantsExist(t *testing.T) {
	m := &Master{Variants: []Variant{
		{Bandwidth: 64000, Codecs: "mp4a.40.2"},
		{Bandwidth: 2500000, Width: 1920, Height: 1080},
		{Bandwidth: 5000000, Width: 3840, Height: 2160},
	}}
	for _, tc := range []struct {
		q    Quality
		want int
	}{
		{Quality{Kind: QualityWorst}, 1},
		{Quality{Kind: QualityHeight, Height: 720}, 1},
		{Quality{Kind: QualityBest}, 2},
	} {
		if got, err := m.Select(tc.q); err != nil || got != tc.want {
			t.Errorf("%+v: got %d, %v; want %d", tc.q, got, err, tc.want)
		}
	}
	noRes := &Master{Variants: []Variant{{Bandwidth: 64000}, {Bandwidth: 128000}}}
	if got, err := noRes.Select(Quality{Kind: QualityWorst}); err != nil || got != 0 {
		t.Errorf("no-resolution worst: got %d, %v; want 0", got, err)
	}
}

func TestSelectTieBreaksByResolution(t *testing.T) {
	m := &Master{Variants: []Variant{{Bandwidth: 1000, Width: 640, Height: 360}, {Bandwidth: 1000, Width: 1280, Height: 720}}}
	if i, _ := m.Select(Quality{Kind: QualityBest}); i != 1 {
		t.Errorf("best tie: %d", i)
	}
	if i, _ := m.Select(Quality{Kind: QualityWorst}); i != 0 {
		t.Errorf("worst tie: %d", i)
	}
}

func parseMedia(t *testing.T, body string) *Media {
	t.Helper()
	p, err := Parse([]byte(body), "https://host.example/v/media.m3u8")
	if err != nil || p.Media == nil {
		t.Fatalf("parse: %v", err)
	}
	return p.Media
}

func TestParseMediaBasics(t *testing.T) {
	m := parseMedia(t, `#EXTM3U
#EXT-X-TARGETDURATION:6
#EXT-X-MEDIA-SEQUENCE:10
#EXTINF:6,
a.ts
#EXT-X-DISCONTINUITY
#EXTINF:6,
sub/b.ts?x=1
#EXT-X-ENDLIST
`)
	if m.Live || m.Container != ContainerTS || m.TargetDuration.Seconds() != 6 || len(m.Segments) != 2 {
		t.Fatalf("media: %+v", m)
	}
	if s := m.Segments[1]; s.URL != "https://host.example/v/sub/b.ts?x=1" || s.Seq != 11 || s.Range != nil || s.Key != nil {
		t.Errorf("segment: %+v", s)
	}
}

func TestParseLive(t *testing.T) {
	if m := parseMedia(t, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\na.ts\n"); !m.Live {
		t.Error("playlist without ENDLIST must be live")
	}
}

func TestGapSegmentsAreDroppedButKeepSequence(t *testing.T) {
	m := parseMedia(t, `#EXTM3U
#EXT-X-TARGETDURATION:2
#EXTINF:2,
a.ts
#EXTINF:2,
#EXT-X-GAP
b.ts
#EXTINF:2,
c.ts
#EXT-X-ENDLIST
`)
	if len(m.Segments) != 2 || m.Segments[1].Seq != 2 || !strings.HasSuffix(m.Segments[1].URL, "c.ts") {
		t.Fatalf("segments: %+v", m.Segments)
	}
}

func TestByteRangeImplicitOffset(t *testing.T) {
	m := parseMedia(t, `#EXTM3U
#EXT-X-TARGETDURATION:2
#EXTINF:2,
#EXT-X-BYTERANGE:100@50
a.ts
#EXTINF:2,
#EXT-X-BYTERANGE:60
a.ts
#EXTINF:2,
#EXT-X-BYTERANGE:10@1000
a.ts
#EXT-X-ENDLIST
`)
	want := []ByteRange{{50, 100}, {150, 60}, {1000, 10}}
	for i, w := range want {
		if r := m.Segments[i].Range; r == nil || *r != w {
			t.Errorf("segment %d range = %v, want %v", i, r, w)
		}
	}
	if h := want[1].Header(); h != "bytes=150-209" {
		t.Errorf("header %q", h)
	}
}

func TestFMP4InitAndMapChange(t *testing.T) {
	m := parseMedia(t, `#EXTM3U
#EXT-X-TARGETDURATION:2
#EXT-X-MAP:URI="init1.mp4"
#EXTINF:2,
a.m4s
#EXTINF:2,
b.m4s
#EXT-X-MAP:URI="init2.mp4",BYTERANGE="20@5"
#EXTINF:2,
c.m4s
#EXT-X-ENDLIST
`)
	if m.Container != ContainerFMP4 || len(m.Segments) != 3 {
		t.Fatalf("media: %+v", m)
	}
	s := m.Segments
	if s[0].Init == nil || s[0].Init != s[1].Init || s[2].Init == s[1].Init {
		t.Fatalf("init sharing: %v %v %v", s[0].Init, s[1].Init, s[2].Init)
	}
	if !strings.HasSuffix(s[2].Init.URL, "init2.mp4") || s[2].Init.Range == nil || *s[2].Init.Range != (ByteRange{5, 20}) {
		t.Errorf("second init: %+v", s[2].Init)
	}
}

func TestContainerFromSegmentExtension(t *testing.T) {
	m := parseMedia(t, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\na.m4s\n#EXT-X-ENDLIST\n")
	if m.Container != ContainerFMP4 {
		t.Error("m4s without MAP should be fMP4")
	}
}

func TestCompatibleExt(t *testing.T) {
	tests := []struct {
		c    Container
		ext  string
		want bool
	}{
		{ContainerTS, ".ts", true},
		{ContainerTS, ".TS", true},
		{ContainerTS, ".mp4", false},
		{ContainerTS, ".mkv", false},
		{ContainerTS, "", true},
		{ContainerTS, ".bin", true},
		{ContainerFMP4, ".mp4", true},
		{ContainerFMP4, ".ts", false},
		{ContainerFMP4, ".webm", false},
	}
	for _, tt := range tests {
		if got := tt.c.CompatibleExt(tt.ext); got != tt.want {
			t.Errorf("%v %q = %v", tt.c, tt.ext, got)
		}
	}
}

func TestKeys(t *testing.T) {
	m := parseMedia(t, `#EXTM3U
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:7
#EXT-X-KEY:METHOD=AES-128,URI="k.bin",IV=0x000102030405060708090a0b0c0d0e0f
#EXTINF:2,
a.ts
#EXTINF:2,
b.ts
#EXT-X-KEY:METHOD=NONE
#EXTINF:2,
c.ts
#EXT-X-KEY:METHOD=AES-128,URI="https://k.example/k2"
#EXTINF:2,
d.ts
#EXT-X-ENDLIST
`)
	s := m.Segments
	if s[0].Key == nil || s[0].Key != s[1].Key || s[0].Key.URL != "https://host.example/v/k.bin" {
		t.Fatalf("key propagation: %+v %+v", s[0].Key, s[1].Key)
	}
	if got := s[0].Key.IVFor(7); got != [16]byte{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15} {
		t.Errorf("explicit IV: %x", got)
	}
	if s[2].Key != nil {
		t.Error("METHOD=NONE must clear the key")
	}
	if s[3].Key == nil || s[3].Key.IV != nil || s[3].Key.URL != "https://k.example/k2" {
		t.Fatalf("fourth key: %+v", s[3].Key)
	}
	var want [16]byte
	want[15], want[14] = 0x01, 0x02 // sequence 0x0201 = 513
	if got := s[3].Key.IVFor(0x0201); got != want {
		t.Errorf("derived IV: %x", got)
	}
}

func TestUnsupportedEncryption(t *testing.T) {
	for name, tag := range map[string]string{
		"sample-aes":     `#EXT-X-KEY:METHOD=SAMPLE-AES,URI="k"`,
		"sample-aes-ctr": `#EXT-X-KEY:METHOD=SAMPLE-AES-CTR,URI="k"`,
		"keyformat":      `#EXT-X-KEY:METHOD=AES-128,URI="skd://x",KEYFORMAT="com.apple.streamingkeydelivery",KEYFORMATVERSIONS="1"`,
	} {
		_, err := Parse([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n"+tag+"\n#EXTINF:2,\na.ts\n#EXT-X-ENDLIST\n"), "https://h/m.m3u8")
		var ue *UnsupportedError
		if !errors.As(err, &ue) {
			t.Errorf("%s: err = %v, want *UnsupportedError", name, err)
		}
	}
}

func TestKeyAfterClearSegmentDoesNotEncryptEarlierSegments(t *testing.T) {
	m := parseMedia(t, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\nclear.m4s\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.bin\"\n#EXTINF:2,\nenc.m4s\n#EXT-X-ENDLIST\n")
	if len(m.Segments) != 2 {
		t.Fatalf("segments = %d, want 2", len(m.Segments))
	}
	if m.Segments[0].Key != nil {
		t.Fatalf("clear segment got key %+v", m.Segments[0].Key)
	}
	if m.Segments[0].Init == nil || m.Segments[0].Init.Key != nil {
		t.Fatalf("clear init got key %+v", m.Segments[0].Init)
	}
	if m.Segments[1].Key == nil || m.Segments[1].Key.URL != "https://host.example/v/k.bin" {
		t.Fatalf("encrypted segment key = %+v", m.Segments[1].Key)
	}

	m2 := parseMedia(t, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-KEY:METHOD=AES-128,URI=\"k.bin\",IV=0x01\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\nenc.m4s\n#EXT-X-ENDLIST\n")
	if m2.Segments[0].Key == nil || m2.Segments[0].Init == nil || m2.Segments[0].Init.Key == nil {
		t.Fatalf("header key must still encrypt init and first segment: %+v", m2.Segments[0])
	}
}

func TestIdentityKeyPreferredOverDRMKey(t *testing.T) {
	m := parseMedia(t, `#EXTM3U
#EXT-X-TARGETDURATION:2
#EXT-X-KEY:METHOD=SAMPLE-AES,URI="skd://x",KEYFORMAT="com.apple.streamingkeydelivery"
#EXT-X-KEY:METHOD=AES-128,URI="k",KEYFORMAT="identity"
#EXTINF:2,
a.ts
#EXT-X-ENDLIST
`)
	if m.Segments[0].Key == nil {
		t.Fatal("identity AES-128 key should be used")
	}
}

func TestParseRejectsNonPlaylist(t *testing.T) {
	if _, err := Parse([]byte("<html>"), "https://h/x"); err == nil {
		t.Error("want error")
	}
}
