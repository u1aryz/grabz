package hls

import "context"

// Limiter bounds in-flight work. Tracks that download together share one Limiter
// so the total stays within the -j budget.
type Limiter struct{ slots chan struct{} }

// NewLimiter returns a Limiter allowing n concurrent holders (at least 1).
func NewLimiter(n int) *Limiter { return &Limiter{slots: make(chan struct{}, max(n, 1))} }

// Size is the maximum number of concurrent holders.
func (l *Limiter) Size() int { return cap(l.slots) }

// Acquire blocks until a slot is free or ctx ends.
func (l *Limiter) Acquire(ctx context.Context) error {
	select {
	case l.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Release frees a slot taken by Acquire.
func (l *Limiter) Release() { <-l.slots }
