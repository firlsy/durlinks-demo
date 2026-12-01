package main

import (
	"sort"
	"sync"
	"time"
)

const (
	loginWindowSize = 10 * time.Minute // failure-count window
	loginMaxFails   = 10               // failures allowed within the window
	loginLockFor    = 5 * time.Minute  // lock duration after exceeding the limit
	// Entry cap: the map must not grow unbounded when attackers flood failed logins with
	// massive numbers of distinct usernames.
	loginMaxEntries = 10000
)

type loginAttempt struct {
	count    int
	firstAt  time.Time
	lockedTo time.Time
}

// loginLimiter caps login failures per "IP|username" to stop brute force.
// The original implementation had no rate limiting at all, and PBKDF2 consumes ~100ms of
// CPU per attempt — effectively a cheap DoS surface.
type loginLimiter struct {
	mu     sync.Mutex
	data   map[string]*loginAttempt
	lastGC time.Time
}

func newLoginLimiter() *loginLimiter {
	return &loginLimiter{data: map[string]*loginAttempt{}}
}

func (l *loginLimiter) blocked(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a, ok := l.data[key]
	if !ok {
		return false, 0
	}
	now := time.Now()
	if a.lockedTo.After(now) {
		return true, time.Until(a.lockedTo)
	}
	if now.Sub(a.firstAt) > loginWindowSize {
		delete(l.data, key)
	}
	return false, 0
}

// reserve atomically consumes one attempt quota before verification starts; it returns
// whether the key is locked. This prevents concurrent requests from all passing the
// blocked() check before fail() runs (TOCTOU).
// Note: on success, call success() to clear the counter; on failure, fail() again is
// not needed because the quota was already consumed.
func (l *loginLimiter) reserve(key string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.gcLocked(now)
	a, ok := l.data[key]
	if ok && a.lockedTo.After(now) {
		return true, time.Until(a.lockedTo)
	}
	// After the lock expires, counting must restart: otherwise count stays at 10, and a
	// user who waits the full 5 minutes and tries once gets locked for another 5 minutes,
	// making the promised "retry in 5 minutes" never come true.
	lockExpired := ok && !a.lockedTo.IsZero()
	if !ok || lockExpired || now.Sub(a.firstAt) > loginWindowSize {
		a = &loginAttempt{count: 1, firstAt: now}
		l.data[key] = a
		return false, 0
	}
	a.count++
	if a.count >= loginMaxFails {
		a.lockedTo = now.Add(loginLockFor)
	}
	return false, 0
}

// fail is kept for compatibility with callers outside reserve; the normal login flow
// uses reserve instead.
func (l *loginLimiter) fail(key string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	l.gcLocked(now)
	a, ok := l.data[key]
	if !ok || now.Sub(a.firstAt) > loginWindowSize {
		l.data[key] = &loginAttempt{count: 1, firstAt: now}
		return
	}
	a.count++
	if a.count >= loginMaxFails {
		a.lockedTo = now.Add(loginLockFor)
	}
}

func (l *loginLimiter) success(key string) {
	l.mu.Lock()
	delete(l.data, key)
	l.mu.Unlock()
}

// queryLimiter is a simple per-key rate limiter for anonymously accessible query endpoints
// (e.g. mfa/check), preventing user enumeration. Requests beyond the cap within the window
// are rejected; there is no lock, the client just waits for the window to slide past.
type queryLimiter struct {
	mu      sync.Mutex
	data    map[string]*queryWindow
	window  time.Duration
	maxHits int
	lastGC  time.Time
}

type queryWindow struct {
	count   int
	firstAt time.Time
}

func newQueryLimiter(window time.Duration, maxHits int) *queryLimiter {
	return &queryLimiter{data: map[string]*queryWindow{}, window: window, maxHits: maxHits}
}

// allow atomically consumes one quota unit and returns true when under the cap.
func (q *queryLimiter) allow(key string) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	// Periodic cleanup keeps the map from being flooded by massive distinct keys
	if now.Sub(q.lastGC) > time.Minute {
		for k, w := range q.data {
			if now.Sub(w.firstAt) > q.window {
				delete(q.data, k)
			}
		}
		q.lastGC = now
		if len(q.data) > 20000 {
			// Must delete down to the threshold: removing a single entry per minute would let
			// floods of distinct IPs keep the map growing forever (memory DoS)
			for k := range q.data {
				delete(q.data, k)
				if len(q.data) <= 15000 {
					break
				}
			}
		}
	}
	w, ok := q.data[key]
	if !ok || now.Sub(w.firstAt) > q.window {
		q.data[key] = &queryWindow{count: 1, firstAt: now}
		return true
	}
	if w.count >= q.maxHits {
		return false
	}
	w.count++
	return true
}

func (l *loginLimiter) gcLocked(now time.Time) {
	if now.Sub(l.lastGC) < time.Minute && len(l.data) < loginMaxEntries {
		return
	}
	l.lastGC = now
	for k, a := range l.data {
		if now.Sub(a.firstAt) > loginWindowSize && !a.lockedTo.After(now) {
			delete(l.data, k)
		}
	}
	if len(l.data) <= loginMaxEntries {
		return
	}
	// Still over the cap: drop the oldest half. Loosening rate limits is preferable to
	// letting memory be exhausted.
	type item struct {
		key     string
		firstAt time.Time
	}
	items := make([]item, 0, len(l.data))
	for k, a := range l.data {
		items = append(items, item{k, a.firstAt})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].firstAt.Before(items[j].firstAt) })
	for i := 0; i < len(items)/2; i++ {
		delete(l.data, items[i].key)
	}
}
