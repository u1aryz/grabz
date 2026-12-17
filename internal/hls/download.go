package hls

import (
	"context"
	"fmt"
	"io"
	"net/http"

	"golang.org/x/sync/errgroup"

	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

// DownloadOptions configures Download.
type DownloadOptions struct {
	// Limiter bounds segments in flight, including finished ones waiting to be written.
	// Share one across tracks that download together.
	Limiter *Limiter
	Track   progress.Track
}

// slot is one segment's result. Its Limiter slot is held until the segment is written.
type slot struct {
	init, data []byte
	err        error
	done       chan struct{}
}

// Download fetches m's segments concurrently and writes them to w in playlist order.
// An fMP4 init section is written before the first segment that uses it.
func Download(ctx context.Context, c *httpx.Client, m *Media, w io.Writer, opt DownloadOptions) error {
	f := &fetcher{c: c, keys: newKeyCache(c), track: opt.Track}
	g, ctx := errgroup.WithContext(ctx)
	order := make(chan *slot, opt.Limiter.Size())

	g.Go(func() error {
		defer close(order)
		var prev *Init
		for _, seg := range m.Segments {
			if err := opt.Limiter.Acquire(ctx); err != nil {
				return err
			}
			s := &slot{done: make(chan struct{})}
			var init *Init
			if seg.Init != prev {
				init = seg.Init
			}
			prev = seg.Init
			g.Go(func() error {
				defer close(s.done)
				if init != nil {
					s.init, s.err = f.blob(ctx, init.URL, init.Range, init.Key, init.Seq)
				}
				if s.err == nil {
					s.data, s.err = f.blob(ctx, seg.URL, seg.Range, seg.Key, seg.Seq)
				}
				return nil
			})
			select {
			case order <- s:
			case <-ctx.Done():
				return ctx.Err()
			}
		}
		return nil
	})

	g.Go(func() error {
		for s := range order {
			select {
			case <-s.done:
			case <-ctx.Done():
				return ctx.Err()
			}
			if s.err != nil {
				return s.err
			}
			for _, b := range [][]byte{s.init, s.data} {
				if _, err := w.Write(b); err != nil {
					return err
				}
			}
			opt.Limiter.Release()
			opt.Track.SegmentDone()
		}
		return nil
	})
	return g.Wait()
}

type fetcher struct {
	c     *httpx.Client
	keys  *keyCache
	track progress.Track
}

// blob fetches one resource (optionally a byte range) and decrypts it when key is set.
func (f *fetcher) blob(ctx context.Context, url string, rng *ByteRange, key *Key, seq uint64) ([]byte, error) {
	var hdr http.Header
	if rng != nil {
		hdr = http.Header{"Range": {rng.Header()}}
	}
	var data []byte
	err := f.c.Fetch(ctx, url, hdr, func(resp *http.Response) error {
		cr := &countingReader{r: resp.Body, track: f.track}
		b, err := io.ReadAll(cr)
		if err != nil {
			f.track.AddBytes(-cr.n)
			return err
		}
		if b, err = sliceRange(b, rng, resp.StatusCode, resp.Header.Get("Content-Range")); err != nil {
			f.track.AddBytes(-cr.n)
			return httpx.Retryable(err)
		}
		data = b
		return nil
	})
	if err != nil {
		return nil, err
	}
	if key == nil {
		return data, nil
	}
	k, err := f.keys.get(ctx, key.URL)
	if err != nil {
		return nil, err
	}
	plain, err := decrypt(data, k, key.IVFor(seq))
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", url, err)
	}
	return plain, nil
}

// sliceRange returns the requested bytes of a response body: a 206 body already is the
// range its Content-Range names, while a 200 means the server ignored Range and sent the
// whole resource.
func sliceRange(b []byte, rng *ByteRange, status int, contentRange string) ([]byte, error) {
	if rng == nil {
		return b, nil
	}
	if status == http.StatusPartialContent {
		first, last, _, ok := httpx.ParseContentRange(contentRange)
		if !ok || first != rng.Offset || last != rng.Offset+rng.Length-1 {
			return nil, fmt.Errorf("server sent Content-Range %q for %s", contentRange, rng.Header())
		}
	}
	if status == http.StatusOK {
		if int64(len(b)) < rng.Offset+rng.Length {
			return nil, io.ErrUnexpectedEOF
		}
		b = b[rng.Offset : rng.Offset+rng.Length]
	}
	if int64(len(b)) != rng.Length {
		return nil, io.ErrUnexpectedEOF
	}
	return b, nil
}

type countingReader struct {
	r     io.Reader
	track progress.Track
	n     int64
}

func (cr *countingReader) Read(p []byte) (int, error) {
	n, err := cr.r.Read(p)
	cr.n += int64(n)
	cr.track.AddBytes(int64(n))
	return n, err
}
