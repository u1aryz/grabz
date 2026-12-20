package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func run(args ...string) (code int, stdout, stderr string) {
	var out, errb bytes.Buffer
	code = Run(context.Background(), "v1.2.3", append([]string{"grabz"}, args...), &out, &errb)
	return code, out.String(), errb.String()
}

func TestVersionAndHelp(t *testing.T) {
	code, out, _ := run("--version")
	if code != 0 || strings.TrimSpace(out) != "grabz v1.2.3" {
		t.Fatalf("version: %d %q", code, out)
	}
	code, out, _ = run("--help")
	if code != 0 || !strings.Contains(out, "--concurrency") || !strings.Contains(out, "--remux") ||
		!strings.Contains(out, "EXIT CODES:") || !strings.Contains(out, "JSON OUTPUT") {
		t.Fatalf("help: %d %q", code, out)
	}
}

func TestUsageErrors(t *testing.T) {
	const u = "http://127.0.0.1:1/v.mp4"
	for name, args := range map[string][]string{
		"no URL":           {},
		"two URLs":         {u, u},
		"bad scheme":       {"ftp://h/v"},
		"bad -j low":       {"-j", "0", u},
		"bad -j high":      {"-j", "65", u},
		"bad -j text":      {"-j", "x", u},
		"bad retries":      {"--retries", "-1", u},
		"bad timeout":      {"--timeout", "0s", u},
		"bad timeout text": {"--timeout", "soon", u},
		"bad duration":     {"--duration", "-5s", u},
		"bad type":         {"--type", "dash", u},
		"bad quality":      {"--quality", "hd", u},
		"bad progress":     {"--progress", "fancy", u},
		"bad header":       {"-H", "nocolon", u},
		"unknown flag":     {"--insecure", u},
		"header name":      {"--retries", "0", "-H", "X@Y: v", u},
		"header name ctl":  {"--retries", "0", "-H", "X\x01Y: v", u},
		"header value ctl": {"--retries", "0", "-H", "X-A: a\x01b", u},
		"header value del": {"--retries", "0", "-H", "X-A: a\x7fb", u},
		"header value lf":  {"--retries", "0", "-H", "X-A: a\nb", u},
		"referer ctl":      {"--retries", "0", "--referer", "http://r/\r\nX: y", u},
		"user agent ctl":   {"--retries", "0", "--user-agent", "ua\x00", u},
	} {
		code, _, errOut := run(args...)
		if code != 2 || errOut == "" {
			t.Errorf("%s: code=%d stderr=%q", name, code, errOut)
		}
	}
}

func TestHeaderValueWithCommaIsAccepted(t *testing.T) {
	_, _, errOut := run("--retries", "0", "-H", "Accept-Language: ja,en-US;q=0.9,en;q=0.8", "http://127.0.0.1:1/v.mp4")
	if strings.Contains(errOut, "invalid header") {
		t.Fatalf("stderr=%q", errOut)
	}
}

func TestUsageErrorIsJSONWhenRequested(t *testing.T) {
	code, out, _ := run("--progress", "json", "-j", "0", "http://h/v.mp4")
	if code != 2 || !strings.Contains(out, `"type":"error"`) || !strings.Contains(out, `"code":"usage"`) {
		t.Fatalf("code=%d stdout=%q", code, out)
	}
}

func TestFlagErrorIsJSONWhenRequested(t *testing.T) {
	const u = "http://h/v.mp4"
	for name, args := range map[string][]string{
		"unknown flag after":  {"--progress", "json", "--insecure", u},
		"unknown flag before": {"--insecure", "--progress=json", u},
		"bad -j text":         {"--progress", "json", "-j", "x", u},
		"missing value":       {"--progress", "json", "-j"},
	} {
		code, out, _ := run(args...)
		var ev map[string]any
		if code != 2 || strings.Count(out, "\n") != 1 || json.Unmarshal([]byte(out), &ev) != nil || ev["type"] != "error" || ev["code"] != "usage" {
			t.Errorf("%s: code=%d stdout=%q", name, code, out)
		}
	}
}

func TestRemuxWithoutFFmpegExitsFiveBeforeNetwork(t *testing.T) {
	code, _, errOut := run("--remux", "--ffmpeg", "/nonexistent/ffmpeg", "http://127.0.0.1:1/v.m3u8")
	if code != 5 || !strings.Contains(errOut, "ffmpeg") {
		t.Errorf("code=%d stderr=%q", code, errOut)
	}
}

func TestParseHeaders(t *testing.T) {
	h, err := parseHeaders([]string{"Cookie: a=b", "x-test:  v ", "Cookie: c=d"})
	if err != nil || h.Get("X-Test") != "v" || len(h.Values("Cookie")) != 2 {
		t.Fatalf("%v %v", h, err)
	}
	if _, err := parseHeaders([]string{": v"}); err == nil {
		t.Fatal("want error")
	}
	h, err = parseHeaders([]string{"X-Tab: a\tb", "X-Obs: café", "x!#$%&'*+-.^_`|~09: v"})
	if err != nil || h.Get("X-Tab") != "a\tb" || h.Get("X-Obs") != "café" {
		t.Fatalf("%v %v", h, err)
	}
}
