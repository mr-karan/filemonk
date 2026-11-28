package middleware

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestPATUsageTrackerCoalescesTouches(t *testing.T) {
	tracker := newPATUsageTracker()
	id := uuid.New()
	now := time.Now()

	if !tracker.shouldTouch(id, now) {
		t.Fatal("first use should be recorded")
	}
	if tracker.shouldTouch(id, now.Add(time.Minute)) {
		t.Fatal("a repeated use inside the interval should be coalesced")
	}
	if !tracker.shouldTouch(id, now.Add(5*time.Minute)) {
		t.Fatal("a use at the next interval should be recorded")
	}
}

func TestPATUsageTrackerEvictsAnOldTokenAtCapacity(t *testing.T) {
	const capacity = 4096
	tracker := newPATUsageTracker()
	now := time.Now()
	old := uuid.New()
	tracker.shouldTouch(old, now)
	for range capacity - 1 {
		tracker.shouldTouch(uuid.New(), now)
	}
	if tracker.shouldTouch(old, now) {
		t.Fatal("old token was evicted before reaching capacity")
	}

	newToken := uuid.New()
	if !tracker.shouldTouch(newToken, now) || tracker.shouldTouch(newToken, now) {
		t.Fatal("a newly seen token should be recorded exactly once")
	}
	if !tracker.shouldTouch(old, now) {
		t.Fatal("the oldest token should be eligible for a new last-used update")
	}
}
