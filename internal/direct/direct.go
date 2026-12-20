// Package direct downloads a plain file, in parallel ranges when the server supports them.
package direct

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

// DefaultChunkSize is the size of one Range request.
const DefaultChunkSize = 8 << 20

// sniffLen is how many leading bytes Probe keeps for content detection: enough for
// #EXTM3U after a UTF-8 BOM.
const sniffLen = 10

// Info describes what Probe learned about a URL.
type Info struct {
	// Size is the total size in bytes, or progress.Unknown.
	Size int64
	// Ranged is true when the server honors Range requests and Size is known.
	Ranged      bool
	ContentType string
	// Validator is the strong ETag, else the Last-Modified, sent as If-Range with each
	// range so that a resource that changes mid-download fails instead of mixing versions.
	Validator string
	// Head holds up to the first bytes of the body, for content sniffing.
	Head []byte
}

// Probe issues GET Range: bytes=0-0 to learn the size and Range support, falling back
// to a plain GET when the server answers 416 Range Not Satisfiable (such as for a 0-byte file).
func Probe(ctx context.Context, c *httpx.Client, url string) (Info, error) {
	info, err := probe(ctx, c, url, http.Header{"Range": {"bytes=0-0"}})
	var he *httpx.Error
	if errors.As(err, &he) && he.Status == http.StatusRequestedRangeNotSatisfiable {
		return probe(ctx, c, url, nil)
	}
	return info, err
}

func probe(ctx context.Context, c *httpx.Client, url string, extra http.Header) (Info, error) {
	info := Info{Size: progress.Unknown}
	err := c.Fetch(ctx, url, extra, func(resp *http.Response) error {
		cur := Info{
			Size:        progress.Unknown,
			ContentType: resp.Header.Get("Content-Type"),
		}
		if cur.Validator = resp.Header.Get("ETag"); len(cur.Validator) < 2 || !strings.HasPrefix(cur.Validator, `"`) || !strings.HasSuffix(cur.Validator, `"`) {
			cur.Validator = resp.Header.Get("Last-Modified")
		}
		if resp.StatusCode == http.StatusPartialContent {
			if _, _, total, ok := httpx.ParseContentRange(resp.Header.Get("Content-Range")); ok && total > 0 {
				cur.Size, cur.Ranged = total, true
			}
		} else if resp.ContentLength >= 0 {
			cur.Size = resp.ContentLength
		}
		head, err := io.ReadAll(io.LimitReader(resp.Body, sniffLen))
		if err != nil {
			return err
		}
		cur.Head = head
		info = cur
		return nil
	})
	return info, err
}

// Options configures Download.
type Options struct {
	Concurrency int
	// ChunkSize overrides DefaultChunkSize when positive.
	ChunkSize int64
	Track     progress.Track
}

// Download writes the resource to f and returns the number of bytes f holds when err is
// nil. With a ranged Info it fetches chunks concurrently, otherwise it streams the body
// from the start.
//
// When info.Size is progress.Unknown a cancelled ctx is a normal stop: Download returns
// nil with everything received so far in f, which may be zero bytes. With a known size a
// cancelled ctx is an error.
//
// A stream of unknown size cannot be fetched again from where it broke, so a failed read
// after data arrived is not retried: Download returns an *httpx.Error together with n > 0,
// the bytes f holds. Every other error comes with n == 0.
func Download(ctx context.Context, c *httpx.Client, url string, info Info, f *os.File, opt Options) (int64, error) {
	if !info.Ranged {
		n, _, err := downloadStream(ctx, c, url, f, opt.Track, info.Size == progress.Unknown, nil)
		return n, err
	}
	chunk := opt.ChunkSize
	if chunk <= 0 {
		chunk = DefaultChunkSize
	}
	if err := downloadRanged(ctx, c, url, f, info, chunk, max(opt.Concurrency, 1), opt.Track); err != nil {
		return 0, err
	}
	return info.Size, nil
}

// Stream downloads url in a single GET without a prior Probe. start is called once on the
// first 2xx response with its Content-Length (or progress.Unknown).
func Stream(ctx context.Context, c *httpx.Client, url string, f *os.File, start func(size int64) progress.Track) (n int64, unknownSize bool, err error) {
	return downloadStream(ctx, c, url, f, nil, false, start)
}

func downloadStream(ctx context.Context, c *httpx.Client, url string, f *os.File, track progress.Track, unknownSize bool, start func(int64) progress.Track) (int64, bool, error) {
	var w *countingWriter
	var broken error
	err := c.Fetch(ctx, url, nil, func(resp *http.Response) error {
		if track == nil {
			size := int64(progress.Unknown)
			if resp.ContentLength >= 0 {
				size = resp.ContentLength
			}
			unknownSize = size == progress.Unknown
			track = start(size)
		}
		if err := f.Truncate(0); err != nil {
			return err
		}
		if w != nil {
			track.AddBytes(-w.n)
		}
		w = &countingWriter{w: io.NewOffsetWriter(f, 0), track: track}
		_, err := io.Copy(w, resp.Body)
		if err != nil && unknownSize && w.n > 0 && w.err == nil && ctx.Err() == nil {
			broken = &httpx.Error{URL: url, Err: err}
			return nil
		}
		return err
	})
	if broken != nil {
		return w.n, unknownSize, broken
	}
	if err != nil && (!unknownSize || ctx.Err() == nil) {
		return 0, unknownSize, err
	}
	var n int64
	if w != nil {
		n = w.n
	}
	return n, unknownSize, nil
}

func downloadRanged(ctx context.Context, c *httpx.Client, url string, f *os.File, info Info, chunk int64, workers int, track progress.Track) error {
	if err := f.Truncate(info.Size); err != nil {
		return err
	}
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for start := int64(0); start < info.Size; start += chunk {
		end := min(start+chunk, info.Size) - 1
		g.Go(func() error { return fetchRange(ctx, c, url, f, info, start, end, track) })
	}
	return g.Wait()
}

func fetchRange(ctx context.Context, c *httpx.Client, url string, f *os.File, info Info, start, end int64, track progress.Track) error {
	hdr := http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", start, end)}}
	if info.Validator != "" {
		hdr.Set("If-Range", info.Validator)
	}
	want := end - start + 1
	return c.Fetch(ctx, url, hdr, func(resp *http.Response) error {
		if resp.StatusCode != http.StatusPartialContent {
			if info.Validator != "" {
				return httpx.NonRetryable(fmt.Errorf("resource changed during the download (HTTP %d to an If-Range request)", resp.StatusCode))
			}
			return httpx.Retryable(fmt.Errorf("server ignored range %d-%d (HTTP %d)", start, end, resp.StatusCode))
		}
		cr := resp.Header.Get("Content-Range")
		if first, last, total, ok := httpx.ParseContentRange(cr); !ok || first != start || last != end || total != -1 && total != info.Size {
			return httpx.Retryable(fmt.Errorf("server sent Content-Range %q for range %d-%d/%d", cr, start, end, info.Size))
		}
		w := &countingWriter{w: io.NewOffsetWriter(f, start), track: track}
		_, err := io.Copy(w, io.LimitReader(resp.Body, want))
		if err == nil && w.n != want {
			err = httpx.Retryable(io.ErrUnexpectedEOF)
		}
		if err != nil {
			track.AddBytes(-w.n)
		}
		return err
	})
}

// countingWriter reports written bytes to the track as they land. err is the last write error.
type countingWriter struct {
	w     io.Writer
	track progress.Track
	n     int64
	err   error
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n, cw.err = cw.n+int64(n), err
	cw.track.AddBytes(int64(n))
	return n, err
}
