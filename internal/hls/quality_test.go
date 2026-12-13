package hls

import "testing"

func TestParseQuality(t *testing.T) {
	for in, want := range map[string]Quality{
		"best": {}, "WORST": {Kind: QualityWorst}, "720": {Kind: QualityHeight, Height: 720},
	} {
		if got, err := ParseQuality(in); err != nil || got != want {
			t.Errorf("%s: %+v %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "0", "-1", "hd", "7.5"} {
		if _, err := ParseQuality(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}
