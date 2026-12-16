// Package direct downloads a plain file, in parallel ranges when the server supports them.
package direct

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sync/errgroup"

	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

// DefaultChunkSize is the size of one Range request.
const DefaultChunkSize = 8 << 20

// sniffLen is how many leading bytes Probe keeps for content detection.
const sniffLen = 7

// Info describes what Probe learned about a URL.
type Info struct {
	// Size is the total size in bytes, or progress.Unknown.
	Size int64
	// Ranged is true when the server honors Range requests and Size is known.
	Ranged      bool
	ContentType string
	// Head holds up to the first bytes of the body, for content sniffing.
	Head []byte
}

// Probe issues GET Range: bytes=0-0 to learn the size and Range support.
func Probe(ctx context.Context, c *httpx.Client, url string) (Info, error) {
	info := Info{Size: progress.Unknown}
	err := c.Fetch(ctx, url, http.Header{"Range": {"bytes=0-0"}}, func(resp *http.Response) error {
		info.ContentType = resp.Header.Get("Content-Type")
		if resp.StatusCode == http.StatusPartialContent {
			if total, ok := parseContentRangeTotal(resp.Header.Get("Content-Range")); ok {
				info.Size, info.Ranged = total, true
			}
		} else {
			info.Size = resp.ContentLength
		}
		head, err := io.ReadAll(io.LimitReader(resp.Body, sniffLen))
		info.Head = head
		return err
	})
	if info.Size < 0 {
		info.Size = progress.Unknown
	}
	return info, err
}

// parseContentRangeTotal extracts the total from "bytes 0-0/12345".
func parseContentRangeTotal(v string) (int64, bool) {
	_, total, ok := strings.Cut(v, "/")
	if !ok || !strings.HasPrefix(v, "bytes ") {
		return 0, false
	}
	n, err := strconv.ParseInt(total, 10, 64)
	return n, err == nil && n > 0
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
func Download(ctx context.Context, c *httpx.Client, url string, info Info, f *os.File, opt Options) (int64, error) {
	if !info.Ranged {
		return downloadStream(ctx, c, url, f, opt.Track, info.Size == progress.Unknown)
	}
	chunk := opt.ChunkSize
	if chunk <= 0 {
		chunk = DefaultChunkSize
	}
	if err := downloadRanged(ctx, c, url, f, info.Size, chunk, max(opt.Concurrency, 1), opt.Track); err != nil {
		return 0, err
	}
	return info.Size, nil
}

func downloadStream(ctx context.Context, c *httpx.Client, url string, f *os.File, track progress.Track, stopOnCancel bool) (int64, error) {
	var w *countingWriter
	err := c.Fetch(ctx, url, nil, func(resp *http.Response) error {
		if err := f.Truncate(0); err != nil {
			return err
		}
		if w != nil {
			track.AddBytes(-w.n)
		}
		w = &countingWriter{w: io.NewOffsetWriter(f, 0), track: track}
		_, err := io.Copy(w, resp.Body)
		return err
	})
	var n int64
	if w != nil {
		n = w.n
	}
	if err != nil && stopOnCancel && ctx.Err() != nil {
		err = nil
	}
	return n, err
}

func downloadRanged(ctx context.Context, c *httpx.Client, url string, f *os.File, size, chunk int64, workers int, track progress.Track) error {
	if err := f.Truncate(size); err != nil {
		return err
	}
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for start := int64(0); start < size; start += chunk {
		end := min(start+chunk, size) - 1
		g.Go(func() error { return fetchRange(ctx, c, url, f, start, end, track) })
	}
	return g.Wait()
}

func fetchRange(ctx context.Context, c *httpx.Client, url string, f *os.File, start, end int64, track progress.Track) error {
	hdr := http.Header{"Range": {fmt.Sprintf("bytes=%d-%d", start, end)}}
	want := end - start + 1
	return c.Fetch(ctx, url, hdr, func(resp *http.Response) error {
		if resp.StatusCode != http.StatusPartialContent {
			return fmt.Errorf("server ignored range %d-%d (HTTP %d)", start, end, resp.StatusCode)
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

// countingWriter reports written bytes to the track as they land.
type countingWriter struct {
	w     io.Writer
	track progress.Track
	n     int64
}

func (cw *countingWriter) Write(p []byte) (int, error) {
	n, err := cw.w.Write(p)
	cw.n += int64(n)
	cw.track.AddBytes(int64(n))
	return n, err
}
