// Package httpx wraps net/http with header injection, timeouts and retry.
package httpx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// retryableStatus lists the HTTP statuses that are retried. Edit here to change the policy.
var retryableStatus = []int{404, 408, 429, 500, 502, 503, 504}

const (
	defaultBackoff = 500 * time.Millisecond
	maxBackoff     = 30 * time.Second
	maxRetryAfter  = 60 * time.Second
)

var errStalled = errors.New("no body data received within the timeout")

// Config configures a Client.
type Config struct {
	// Headers are sent on every request (from -H), except Range, which only grabz sets.
	// Host becomes the request's Host. They override UserAgent and Referer; per-request
	// headers override them.
	Headers   http.Header
	Referer   string
	UserAgent string
	// Retries is the number of retries after the first attempt.
	Retries int
	// Timeout bounds dial, TLS, response headers and body read stalls.
	Timeout time.Duration
	// Backoff is the first retry delay. Zero means 500ms.
	Backoff time.Duration
}

// Error reports a request that failed after retries or failed fast.
type Error struct {
	URL string
	// Status is the last HTTP status, or 0 for a network error.
	Status  int
	Err     error
	noRetry bool
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("GET %s: HTTP %d", e.URL, e.Status)
	}
	return fmt.Sprintf("GET %s: %v", e.URL, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Client sends requests with the configured headers, timeouts and retry policy.
type Client struct {
	cfg  Config
	http *http.Client
}

// New returns a Client for cfg.
func New(cfg Config) *Client {
	if cfg.Backoff <= 0 {
		cfg.Backoff = defaultBackoff
	}
	if len(cfg.Headers) > 0 {
		norm := make(http.Header, len(cfg.Headers))
		for k, vs := range cfg.Headers {
			if len(vs) == 0 {
				continue
			}
			ck := http.CanonicalHeaderKey(k)
			norm[ck] = append(norm[ck], vs...)
		}
		cfg.Headers = norm
	}
	dialer := &net.Dialer{Timeout: cfg.Timeout, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		TLSHandshakeTimeout:   cfg.Timeout,
		ResponseHeaderTimeout: cfg.Timeout,
		MaxIdleConnsPerHost:   64,
		ForceAttemptHTTP2:     true,
	}
	hc := &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if prev := via[len(via)-1]; prev.Host != "" && req.URL.Host == prev.URL.Host {
				req.Host = prev.Host
			}
			return nil
		},
	}
	return &Client{cfg: cfg, http: hc}
}

// Retryable marks err as worth retrying when returned from a Fetch handler.
func Retryable(err error) error { return &retryableError{err} }

// NonRetryable marks err as an HTTP-layer failure that Fetch must not retry.
func NonRetryable(err error) error { return &nonRetryableError{err} }

type retryableError struct{ err error }

func (e *retryableError) Error() string { return e.err.Error() }
func (e *retryableError) Unwrap() error { return e.err }

type nonRetryableError struct{ err error }

func (e *nonRetryableError) Error() string { return e.err.Error() }
func (e *nonRetryableError) Unwrap() error { return e.err }

// Fetch issues GET url and passes each 2xx response to handle. Failed attempts are retried
// when the status is retryable, the connection fails, the body read fails, or handle
// returns an error wrapped by Retryable. handle must be safe to run again from scratch.
func (c *Client) Fetch(ctx context.Context, url string, extra http.Header, handle func(*http.Response) error) error {
	var last *Error
	for attempt := 0; ; attempt++ {
		retryAfter, err := c.attempt(ctx, url, extra, handle)
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var he *Error
		if !errors.As(err, &he) {
			return err
		}
		last = he
		if !c.shouldRetry(err) || attempt >= c.cfg.Retries {
			return last
		}
		wait := max(backoff(c.cfg.Backoff, attempt), retryAfter)
		slog.Warn("retrying", "attempt", fmt.Sprintf("%d/%d", attempt+1, c.cfg.Retries), "wait", wait, "err", last)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (c *Client) shouldRetry(err error) bool {
	var he *Error
	if !errors.As(err, &he) || he.noRetry {
		return false
	}
	if he.Status == 0 {
		return true
	}
	for _, s := range retryableStatus {
		if he.Status == s {
			return true
		}
	}
	return false
}

// attempt runs one request. A non-*Error return is permanent and carries the handler error.
func (c *Client) attempt(ctx context.Context, url string, extra http.Header, handle func(*http.Response) error) (time.Duration, error) {
	reqCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	if c.cfg.UserAgent != "" {
		req.Header.Set("User-Agent", c.cfg.UserAgent)
	}
	if c.cfg.Referer != "" {
		req.Header.Set("Referer", c.cfg.Referer)
	}
	for k, vs := range c.cfg.Headers {
		switch k {
		case "Range":
		case "Host":
			req.Host = vs[0]
		default:
			req.Header[k] = append([]string(nil), vs...)
		}
	}
	for k, vs := range extra {
		req.Header[k] = append([]string(nil), vs...)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, &Error{URL: url, Err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		var ra time.Duration
		if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode == http.StatusServiceUnavailable {
			ra = parseRetryAfter(resp.Header.Get("Retry-After"))
		}
		return ra, &Error{URL: url, Status: resp.StatusCode, Err: errors.New(resp.Status)}
	}
	body := &stallBody{rc: resp.Body, ctx: reqCtx, timeout: c.cfg.Timeout}
	if c.cfg.Timeout > 0 {
		body.timer = time.AfterFunc(c.cfg.Timeout, func() { cancel(errStalled) })
		defer body.timer.Stop()
	}
	resp.Body = body
	if err := handle(resp); err != nil {
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		var nre *nonRetryableError
		var re *retryableError
		switch {
		case errors.As(err, &nre):
			return 0, &Error{URL: url, Err: err, noRetry: true}
		case body.failed || errors.As(err, &re):
			return 0, &Error{URL: url, Err: err}
		default:
			return 0, err
		}
	}
	return 0, nil
}

// stallBody cancels the request with errStalled when no body bytes arrive within timeout,
// and reports errStalled as the read error, whatever error the transport returns for it.
type stallBody struct {
	rc      io.ReadCloser
	ctx     context.Context
	timer   *time.Timer
	timeout time.Duration
	failed  bool
}

func (b *stallBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 && b.timer != nil {
		b.timer.Reset(b.timeout)
	}
	if err != nil && err != io.EOF {
		b.failed = true
		if errors.Is(context.Cause(b.ctx), errStalled) {
			err = errStalled
		}
	}
	return n, err
}

func (b *stallBody) Close() error { return b.rc.Close() }

func backoff(base time.Duration, attempt int) time.Duration {
	d := min(base<<min(attempt, 20), maxBackoff)
	return d/2 + rand.N(d/2+1) //nolint:gosec // jitter needs no cryptographic randomness
}

// ParseContentRange parses a Content-Range of the form "bytes first-last/complete".
// complete is -1 when the server sends "*". The unit is case-insensitive (RFC 9110).
func ParseContentRange(v string) (first, last, complete int64, ok bool) {
	unit, spec, ok := strings.Cut(v, " ")
	if !ok || !strings.EqualFold(unit, "bytes") {
		return 0, 0, 0, false
	}
	rng, size, ok := strings.Cut(spec, "/")
	if !ok {
		return 0, 0, 0, false
	}
	a, b, ok := strings.Cut(rng, "-")
	if !ok {
		return 0, 0, 0, false
	}
	first, err1 := strconv.ParseInt(a, 10, 64)
	last, err2 := strconv.ParseInt(b, 10, 64)
	complete = -1
	var err3 error
	if size != "*" {
		complete, err3 = strconv.ParseInt(size, 10, 64)
	}
	if errors.Join(err1, err2, err3) != nil || first < 0 || last < first || complete != -1 && complete <= last {
		return 0, 0, 0, false
	}
	return first, last, complete, true
}

func parseRetryAfter(v string) time.Duration {
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return min(time.Duration(secs)*time.Second, maxRetryAfter)
	}
	if t, err := http.ParseTime(v); err == nil {
		return min(max(time.Until(t), 0), maxRetryAfter)
	}
	return 0
}
