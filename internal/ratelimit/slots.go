package ratelimit

import "sync"

// Slots bounds how much work one caller has running at once.
type Slots struct {
	mu    sync.Mutex
	limit int
	inUse map[string]int
}

func NewSlots(limit int) *Slots {
	return &Slots{limit: limit, inUse: make(map[string]int)}
}

// Acquire reports whether key has a free slot and takes it. The caller must
// Release a slot that it got.
func (s *Slots) Acquire(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse[key] >= s.limit {
		return false
	}
	s.inUse[key]++
	return true
}

func (s *Slots) Release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inUse[key]--; s.inUse[key] == 0 {
		delete(s.inUse, key)
	}
}
