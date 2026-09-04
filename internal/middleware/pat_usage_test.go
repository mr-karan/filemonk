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
	if !tracker.shouldTouch(id, now.Add(patLastUsedInterval)) {
		t.Fatal("a use at the next interval should be recorded")
	}
}

func TestPATUsageTrackerIsBounded(t *testing.T) {
	tracker := newPATUsageTracker()
	now := time.Now()
	for range patUsageMaxEntries + 10 {
		tracker.shouldTouch(uuid.New(), now)
	}

	tracker.mu.Lock()
	defer tracker.mu.Unlock()
	if got := len(tracker.seen); got != patUsageMaxEntries {
		t.Fatalf("tracked PATs = %d, want cap %d", got, patUsageMaxEntries)
	}
}
