package tunnel

import (
	"math/rand/v2"
	"time"
)

// backoff produces delays that double from min to max. Each is drawn from the
// upper half of its range, so many clients do not return at the same moment.
type backoff struct {
	min, max time.Duration
	ceiling  time.Duration
}

func (b *backoff) next() time.Duration {
	b.ceiling = min(max(b.ceiling*2, b.min), b.max)
	half := b.ceiling / 2
	return half + rand.N(b.ceiling-half+1)
}

func (b *backoff) reset() { b.ceiling = 0 }
