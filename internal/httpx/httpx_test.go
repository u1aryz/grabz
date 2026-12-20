package httpx

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func newClient(retries int) *Client {
	return New(Config{Retries: retries, Timeout: 2 * time.Second, Backoff: time.Millisecond})
}

// get fetches url with extra headers and returns the whole body.
func get(ctx context.Context, c *Client, url string, extra http.Header) ([]byte, error) {
	var body []byte
	err := c.Fetch(ctx, url, extra, func(resp *http.Response) error {
		b, err := io.ReadAll(resp.Body)
		body = b
		return err
	})
	return body, err
}

func TestHeadersOnEveryRequest(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer srv.Close()
	c := New(Config{
		Headers:   http.Header{"X-Test": {"a"}, "Cookie": {"k=v"}},
		Referer:   "https://ref.example/",
		UserAgent: "grabz/test",
		Timeout:   time.Second,
	})
	if _, err := get(context.Background(), c, srv.URL, http.Header{"Range": {"bytes=0-0"}}); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"X-Test": "a", "Cookie": "k=v", "Referer": "https://ref.example/",
		"User-Agent": "grabz/test", "Range": "bytes=0-0",
	} {
		if got.Get(k) != want {
			t.Errorf("header %s = %q, want %q", k, got.Get(k), want)
		}
	}
}

func TestHeaderPrecedence(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer srv.Close()
	c := New(Config{
		Headers: http.Header{
			"User-Agent": {"custom-ua"},
			"Referer":    {"https://header.example/"},
			"Range":      {"bytes=5-9"},
		},
		Referer:   "https://flag.example/",
		UserAgent: "grabz/test",
		Timeout:   time.Second,
	})
	if _, err := get(context.Background(), c, srv.URL, http.Header{"Range": {"bytes=0-0"}}); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{
		"User-Agent": "custom-ua", "Referer": "https://header.example/", "Range": "bytes=0-0",
	} {
		if vs := got.Values(k); len(vs) != 1 || vs[0] != want {
			t.Errorf("header %s = %q, want [%q]", k, vs, want)
		}
	}
}

func TestHeaderRangeNeverSent(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
	}))
	defer srv.Close()
	c := New(Config{Headers: http.Header{"Range": {"bytes=5-9"}}, Timeout: time.Second})
	if _, err := get(context.Background(), c, srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if vs := got.Values("Range"); len(vs) != 0 {
		t.Errorf("Range = %q, want none", vs)
	}
}

func TestHeaderHostSetsRequestHost(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Host
	}))
	defer srv.Close()
	c := New(Config{Headers: http.Header{"Host": {"video.example"}}, Timeout: time.Second})
	if _, err := get(context.Background(), c, srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if got != "video.example" {
		t.Errorf("Host = %q, want %q", got, "video.example")
	}
}

func TestHeaderHostNotSentToRedirectTargetOnAnotherHost(t *testing.T) {
	var got string
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Host
	}))
	defer target.Close()
	srv := httptest.NewServer(http.RedirectHandler(target.URL, http.StatusFound))
	defer srv.Close()
	c := New(Config{Headers: http.Header{"Host": {"video.example"}}, Timeout: time.Second})
	if _, err := get(context.Background(), c, srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if want := target.Listener.Addr().String(); got != want {
		t.Errorf("Host = %q, want %q", got, want)
	}
}

func TestHeaderHostKeptOnSameHostRedirect(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/start" {
			http.Redirect(w, r, "/final", http.StatusFound)
			return
		}
		got = r.Host
	}))
	defer srv.Close()
	c := New(Config{Headers: http.Header{"Host": {"video.example"}}, Timeout: time.Second})
	if _, err := get(context.Background(), c, srv.URL+"/start", nil); err != nil {
		t.Fatal(err)
	}
	if got != "video.example" {
		t.Errorf("Host = %q, want %q", got, "video.example")
	}
}

func TestNonCanonicalAndEmptyHeadersAndZeroTimeout(t *testing.T) {
	var gotHost string
	var gotRange []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHost = r.Host
		gotRange = r.Header.Values("Range")
		_, _ = io.WriteString(w, "ok")
	}))
	defer srv.Close()
	c := New(Config{
		Headers: http.Header{
			"range": {"bytes=0-1"},
			"host":  {"canon.example"},
			"X-Nil": {},
		},
	})
	b, err := get(context.Background(), c, srv.URL, nil)
	if err != nil || string(b) != "ok" || gotHost != "canon.example" || len(gotRange) != 0 {
		t.Fatalf("b=%q host=%q range=%v err=%v", b, gotHost, gotRange, err)
	}
	cEmptyHost := New(Config{Headers: http.Header{"Host": {}}})
	if _, err := get(context.Background(), cEmptyHost, srv.URL, nil); err != nil {
		t.Fatalf("empty Host slice failed: %v", err)
	}
}

func TestRetryStatusThenSuccess(t *testing.T) {
	for _, status := range []int{404, 429, 500, 503} {
		var n atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if n.Add(1) == 1 {
				w.WriteHeader(status)
				return
			}
			_, _ = io.WriteString(w, "ok")
		}))
		b, err := get(context.Background(), newClient(3), srv.URL, nil)
		srv.Close()
		if err != nil || string(b) != "ok" || n.Load() != 2 {
			t.Errorf("status %d: body=%q err=%v attempts=%d", status, b, err, n.Load())
		}
	}
}

func TestFailFastOnOtherClientErrors(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusForbidden)
	}))
	defer srv.Close()
	_, err := get(context.Background(), newClient(5), srv.URL, nil)
	var he *Error
	if !errors.As(err, &he) || he.Status != 403 || n.Load() != 1 {
		t.Fatalf("err=%v attempts=%d", err, n.Load())
	}
}

func TestRetriesExhausted(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	_, err := get(context.Background(), newClient(2), srv.URL, nil)
	var he *Error
	if !errors.As(err, &he) || he.Status != 500 || n.Load() != 3 {
		t.Fatalf("err=%v attempts=%d", err, n.Load())
	}
}

func TestNetworkErrorRetried(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	_, err := get(context.Background(), newClient(1), url, nil)
	var he *Error
	if !errors.As(err, &he) || he.Status != 0 {
		t.Fatalf("err=%v", err)
	}
}

func TestRetryAfterHonored(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if n.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
	}))
	defer srv.Close()
	start := time.Now()
	if _, err := get(context.Background(), newClient(1), srv.URL, nil); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 900*time.Millisecond {
		t.Fatalf("returned after %v, want >= 1s", time.Since(start))
	}
}

func TestHandlerRetryableError(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	err := newClient(2).Fetch(context.Background(), srv.URL, nil, func(*http.Response) error {
		if n.Add(1) < 3 {
			return Retryable(io.ErrUnexpectedEOF)
		}
		return nil
	})
	if err != nil || n.Load() != 3 {
		t.Fatalf("err=%v attempts=%d", err, n.Load())
	}
}

func TestHandlerNonRetryableError(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	err := newClient(3).Fetch(context.Background(), srv.URL, nil, func(*http.Response) error {
		n.Add(1)
		return NonRetryable(errors.New("resource changed"))
	})
	var he *Error
	if !errors.As(err, &he) || n.Load() != 1 {
		t.Fatalf("err=%v attempts=%d, want *Error with 1 attempt", err, n.Load())
	}
}

func TestHandlerPermanentError(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	want := errors.New("disk full")
	err := newClient(3).Fetch(context.Background(), srv.URL, nil, func(*http.Response) error {
		n.Add(1)
		return want
	})
	if !errors.Is(err, want) || n.Load() != 1 {
		t.Fatalf("err=%v attempts=%d", err, n.Load())
	}
}

func TestContextCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := get(ctx, newClient(3), srv.URL, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err=%v", err)
	}
}

func TestBodyStallTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "10")
		_, _ = io.WriteString(w, "abc")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := New(Config{Timeout: 100 * time.Millisecond})
	start := time.Now()
	_, err := get(context.Background(), c, srv.URL, nil)
	var he *Error
	if !errors.As(err, &he) || errors.Is(err, context.Canceled) || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %v", err, time.Since(start))
	}
}

func TestParseContentRange(t *testing.T) {
	type want struct {
		first, last, complete int64
		ok                    bool
	}
	for v, w := range map[string]want{
		"bytes 0-0/12345": {0, 0, 12345, true},
		"bytes 5-9/*":     {5, 9, -1, true},
		"BYTES 0-0/1":     {0, 0, 1, true},
		"Bytes 5-9/*":     {5, 9, -1, true},
		"bytes 5-9/9":     {},
		"bytes 9-5/100":   {},
		"bytes */100":     {},
		"items 0-0/1":     {},
		"":                {},
	} {
		first, last, complete, ok := ParseContentRange(v)
		if (want{first, last, complete, ok}) != w {
			t.Errorf("%q = %d, %d, %d, %v, want %+v", v, first, last, complete, ok, w)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	if parseRetryAfter("") != 0 || parseRetryAfter("bogus") != 0 {
		t.Error("invalid values must give 0")
	}
	if parseRetryAfter("5") != 5*time.Second || parseRetryAfter("9999") != maxRetryAfter {
		t.Error("seconds not parsed or capped")
	}
}
