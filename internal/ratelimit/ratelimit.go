// Package ratelimit bounds how often one caller may attempt something.
//
// It lives in its own package because two packages need to share a single
// instance: the JSON login endpoint in internal/handler and the HTML login
// form in internal/web are two doors to the same password check, and giving
// them a limiter each would just double the allowance for anyone willing to
// use both.
package ratelimit

import (
	"container/heap"
	"sync"
	"time"
)

// Limiter counts events per key inside a sliding window and reports when
// a key has exceeded its allowance.
//
// Unlike the password limiter this counts *every* attempt, not just failures:
// for an anonymous upload there is no such thing as a failed attempt to
// throttle, and the resource being spent is the successful path.
type Limiter struct {
	mu     sync.Mutex
	limit  int
	window time.Duration
	counts map[string]*windowCount
	expiry windowExpiryHeap
}

type windowCount struct {
	key       string
	count     int
	resetTime time.Time
	index     int
}

type windowExpiryHeap []*windowCount

func (h windowExpiryHeap) Len() int           { return len(h) }
func (h windowExpiryHeap) Less(i, j int) bool { return h[i].resetTime.Before(h[j].resetTime) }
func (h windowExpiryHeap) Swap(i, j int) {
	h[i], h[j] = h[j], h[i]
	h[i].index = i
	h[j].index = j
}
func (h *windowExpiryHeap) Push(x any) {
	c := x.(*windowCount)
	c.index = len(*h)
	*h = append(*h, c)
}
func (h *windowExpiryHeap) Pop() any {
	old := *h
	n := len(old)
	c := old[n-1]
	c.index = -1
	*h = old[:n-1]
	return c
}

// New creates a limiter allowing limit events per key per window.
//
// A limit of zero or less disables it: every key is permitted and nothing is
// counted. That is an escape hatch worth having, because this keys on client
// address and an instance behind a proxy it does not trust sees one address for
// the entire internet — at which point the ceiling stops being a defence and
// becomes an outage nobody can undo without a deploy.
func New(limit int, window time.Duration) *Limiter {
	return &Limiter{
		limit:  limit,
		window: window,
		counts: make(map[string]*windowCount),
	}
}

// Allow records an attempt against key and reports whether it is within the
// allowance. Check and charge in one step, for the callers where every attempt
// is a cost.
func (r *Limiter) Allow(key string) bool {
	if r.limit <= 0 {
		return true
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	r.sweep(now)
	c, ok := r.counts[key]
	if !ok || now.After(c.resetTime) {
		r.add(key, now)
		return true
	}

	c.count++
	return c.count <= r.limit
}

// Permitted reports whether key is within its allowance without charging it.
//
// Paired with Record, this separates "may they try" from "that try cost
// something", which is what lets a caller charge only for failures. Charging
// for success looks harmless and is not: a shared office address is one key, so
// twenty colleagues signing in on a Monday morning would spend an allowance
// meant to stop one attacker guessing, and lock each other out.
func (r *Limiter) Permitted(key string) bool {
	if r.limit <= 0 {
		return true
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	c, ok := r.counts[key]
	if !ok || time.Now().After(c.resetTime) {
		return true
	}
	return c.count < r.limit
}

// Record charges one event against key.
func (r *Limiter) Record(key string) {
	// Nothing is counted when the limiter is off, so the map cannot grow while
	// disabled and re-enabling starts from a clean slate rather than from a
	// backlog of attempts nobody was being judged on.
	if r.limit <= 0 {
		return
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	r.sweep(now)
	c, ok := r.counts[key]
	if !ok || now.After(c.resetTime) {
		r.add(key, now)
		return
	}
	c.count++
}

// sweep drops expired keys in O(expired log N), rather than scanning every
// attacker-supplied key on an ordinary request. The heap only contains live
// counters, so its size stays equal to the map's size.
func (r *Limiter) sweep(now time.Time) {
	for len(r.expiry) > 0 && !now.Before(r.expiry[0].resetTime) {
		c := heap.Pop(&r.expiry).(*windowCount)
		if r.counts[c.key] == c {
			delete(r.counts, c.key)
		}
	}
}

func (r *Limiter) add(key string, now time.Time) {
	if len(r.counts) == maxTrackedKeys {
		oldest := heap.Pop(&r.expiry).(*windowCount)
		delete(r.counts, oldest.key)
	}
	c := &windowCount{key: key, count: 1, resetTime: now.Add(r.window), index: -1}
	r.counts[key] = c
	heap.Push(&r.expiry, c)
}

const maxTrackedKeys = 65536
