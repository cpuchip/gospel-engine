package mcpoauth

import (
	"math"
	"sync"
	"time"
)

type ipBucket struct {
	tokens float64
	last   time.Time
}

// IPLimiter is an in-memory per-IP token bucket for OAuth registration and
// token endpoints, with periodic sweeping of idle entries.
type IPLimiter struct {
	mu        sync.Mutex
	buckets   map[string]*ipBucket
	capacity  float64
	perSecond float64
	idleAfter time.Duration
	now       func() time.Time
	lastSweep time.Time
}

// NewIPLimiter creates a limiter refilling rate requests per window, with burst
// capacity.
func NewIPLimiter(rate int, window time.Duration, burst int, now func() time.Time) *IPLimiter {
	if now == nil {
		now = time.Now
	}
	if burst <= 0 {
		burst = rate
	}
	return &IPLimiter{
		buckets:   map[string]*ipBucket{},
		capacity:  float64(burst),
		perSecond: float64(rate) / window.Seconds(),
		idleAfter: max(window, 10*time.Minute),
		now:       now,
	}
}

// Allow consumes one request for key and returns (true, 0) or (false, wait).
func (l *IPLimiter) Allow(key string) (bool, time.Duration) {
	if l == nil {
		return true, 0
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if now.Sub(l.lastSweep) >= time.Minute {
		l.lastSweep = now
		for k, b := range l.buckets {
			if now.Sub(b.last) > l.idleAfter {
				delete(l.buckets, k)
			}
		}
	}
	b, ok := l.buckets[key]
	if !ok {
		b = &ipBucket{tokens: l.capacity, last: now}
		l.buckets[key] = b
	}
	if el := now.Sub(b.last).Seconds(); el > 0 {
		b.tokens = math.Min(l.capacity, b.tokens+el*l.perSecond)
	}
	b.last = now
	if b.tokens >= 1 {
		b.tokens--
		return true, 0
	}
	wait := time.Duration((1 - b.tokens) / l.perSecond * float64(time.Second))
	return false, wait
}
