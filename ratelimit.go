package main

import (
	"sync"
	"time"
)

// maxRateLimitKeys bounds the memory of a limiter. Keys must be short, too.
const maxRateLimitKeys = 10000

// rateLimiter allows a number of attempts per key in a fixed time window. It is
// in memory, which is enough for the app's single process.
type rateLimiter struct {
	limit  int
	window time.Duration

	mu   sync.Mutex
	hits map[string]rateWindow
}

type rateWindow struct {
	count int
	ends  time.Time
}

func newRateLimiter(limit int, window time.Duration) *rateLimiter {
	return &rateLimiter{limit: limit, window: window, hits: make(map[string]rateWindow)}
}

// take uses up one attempt. If none are left, it returns how long to wait. A full
// limiter forgets some other key instead of refusing a new one, because otherwise
// attempts with made-up keys could lock everyone out.
func (l *rateLimiter) take(key string, now time.Time) (wait time.Duration, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	hit, known := l.hits[key]
	if !known && len(l.hits) >= maxRateLimitKeys {
		l.makeRoom(now)
	}
	if !known || !now.Before(hit.ends) {
		hit = rateWindow{ends: now.Add(l.window)}
	}
	if hit.count >= l.limit {
		return hit.ends.Sub(now), false
	}
	hit.count++
	l.hits[key] = hit
	return 0, true
}

// makeRoom removes all expired keys, or any one key if none has expired.
func (l *rateLimiter) makeRoom(now time.Time) {
	var victim string
	for key, hit := range l.hits {
		if !now.Before(hit.ends) {
			delete(l.hits, key)
		}
		victim = key
	}
	if len(l.hits) >= maxRateLimitKeys {
		delete(l.hits, victim)
	}
}

// reset forgets the key's attempts.
func (l *rateLimiter) reset(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.hits, key)
}
