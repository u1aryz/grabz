package hls

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"golang.org/x/sync/errgroup"

	"github.com/u1aryz/grabz/internal/httpx"
	"github.com/u1aryz/grabz/internal/progress"
)

const defaultMaxSegmentSize int64 = 512 << 20

// DownloadOptions configures Download.
type DownloadOptions struct {
	// Limiter bounds segments in flight, including finished ones waiting to be written.
	// Share one across tracks that download together.
	Limiter *Limiter
	Track   progress.Track
	// MaxSegmentSize overrides the default 512 MiB cap per buffered segment when positive.
	MaxSegmentSize int64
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
	f := &fetcher{c: c, keys: newKeyCache(c), track: opt.Track, maxSize: opt.MaxSegmentSize}
	parentCtx := ctx
	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	g, ctx := errgroup.WithContext(ctx)
	order := make(chan *slot, opt.Limiter.Size())

	g.Go(func() error {
		defer close(order)
		var prev *Init
		for _, seg := range m.Segments {
			if err := opt.Limiter.Acquire(ctx); err != nil {
				return nil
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
					s.data, s.err = f.segment(ctx, seg)
				}
				return nil
			})
			order <- s
		}
		return nil
	})

	g.Go(func() error {
		var writeErr error
		for s := range order {
			<-s.done
			if writeErr == nil {
				if s.err != nil {
					writeErr = s.err
					cancel()
				} else {
					for _, b := range [][]byte{s.init, s.data} {
						if _, err := w.Write(b); err != nil {
							writeErr = err
							cancel()
							break
						}
					}
					if writeErr == nil {
						opt.Track.SegmentDone()
					}
				}
			}
			opt.Limiter.Release()
		}
		if writeErr != nil {
			return writeErr
		}
		return parentCtx.Err()
	})
	return g.Wait()
}

type fetcher struct {
	c       *httpx.Client
	keys    *keyCache
	track   progress.Track
	maxSize int64
}

func (f *fetcher) maxSegmentSize() int64 {
	if f.maxSize > 0 {
		return f.maxSize
	}
	return defaultMaxSegmentSize
}

// segment fetches seg's media data and drops an image that disguises a TS segment
// (see stripImagePrefix). fMP4 segments (those with an EXT-X-MAP init section) are
// returned unchanged.
func (f *fetcher) segment(ctx context.Context, seg Segment) ([]byte, error) {
	b, err := f.blob(ctx, seg.URL, seg.Range, seg.Key, seg.Seq)
	if err != nil {
		return nil, err
	}
	if seg.Init != nil {
		return b, nil
	}
	return stripImagePrefix(b), nil
}

// blob fetches one resource (optionally a byte range) and decrypts it when key is set.
func (f *fetcher) blob(ctx context.Context, url string, rng *ByteRange, key *Key, seq uint64) ([]byte, error) {
	limit := f.maxSegmentSize()
	if rng != nil && rng.Length > limit {
		return nil, fmt.Errorf("segment %s larger than %d bytes", url, limit)
	}
	var hdr http.Header
	if rng != nil {
		hdr = http.Header{"Range": {rng.Header()}}
	}
	var data []byte
	err := f.c.Fetch(ctx, url, hdr, func(resp *http.Response) error {
		body, err := rangeBody(resp, rng)
		if err != nil {
			return err
		}
		cr := &countingReader{r: io.LimitReader(body, limit+1), track: f.track}
		b, err := io.ReadAll(cr)
		switch {
		case err != nil:
		case int64(len(b)) > limit:
			err = fmt.Errorf("segment %s larger than %d bytes", url, limit)
		case len(b) == 0:
			err = httpx.Retryable(errors.New("empty response body"))
		case rng != nil && int64(len(b)) != rng.Length:
			err = httpx.Retryable(io.ErrUnexpectedEOF)
		}
		if err != nil {
			f.track.AddBytes(-cr.n)
			return err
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
	plain, err := decryptInPlace(data, k, key.IVFor(seq))
	if err != nil {
		return nil, fmt.Errorf("decrypt %s: %w", url, err)
	}
	return plain, nil
}

// rangeBody returns the part of a response body that holds rng: a 206 body already is the
// range its Content-Range names, so it reads one byte more to let the caller reject a longer
// body, while any other status means the server ignored Range and sent the whole resource,
// so the bytes before the range are skipped.
func rangeBody(resp *http.Response, rng *ByteRange) (io.Reader, error) {
	if rng == nil {
		return resp.Body, nil
	}
	if resp.StatusCode == http.StatusPartialContent {
		cr := resp.Header.Get("Content-Range")
		if first, last, _, ok := httpx.ParseContentRange(cr); !ok || first != rng.Offset || last != rng.Offset+rng.Length-1 {
			return nil, httpx.Retryable(fmt.Errorf("server sent Content-Range %q for %s", cr, rng.Header()))
		}
		return io.LimitReader(resp.Body, rng.Length+1), nil
	}
	if _, err := io.CopyN(io.Discard, resp.Body, rng.Offset); err != nil {
		if errors.Is(err, io.EOF) {
			err = httpx.Retryable(io.ErrUnexpectedEOF)
		}
		return nil, err
	}
	return io.LimitReader(resp.Body, rng.Length), nil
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
