package ratelimit

import (
	"fmt"
	"testing"
	"testing/synctest"
	"time"
)

// TestPermittedDoesNotCharge is the distinction the login paths depend on.
//
// Allow both asks and charges, which is right where every attempt costs
// something. Sign-in is not that: a successful login has proved the caller
// legitimate, and charging for it makes the ceiling scale with how busy the
// instance is rather than with how much guessing is happening. Behind one
// egress address that means colleagues locking each other out.
func TestPermittedDoesNotCharge(t *testing.T) {
	r := New(3, time.Hour)

	for range 100 {
		if !r.Permitted("office") {
			t.Fatal("asking used up the allowance")
		}
	}

	// Three failures fit; the fourth does not.
	for i := range 3 {
		r.Record("office")
		if !r.Permitted("office") && i < 2 {
			t.Fatalf("refused after %d of 3 failures", i+1)
		}
	}
	if r.Permitted("office") {
		t.Fatal("a fourth attempt was permitted past a limit of 3")
	}

	// And one key's failures do not touch another's.
	if !r.Permitted("elsewhere") {
		t.Fatal("one key's failures spent another key's allowance")
	}
}

func TestWindowExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := New(1, time.Minute)
		r.Record("k")
		time.Sleep(time.Minute - time.Nanosecond)
		if r.Permitted("k") {
			t.Fatal("the allowance returned before the window expired")
		}
		time.Sleep(2 * time.Nanosecond)
		if !r.Permitted("k") {
			t.Fatal("the allowance never came back after the window passed")
		}
	})
}

// TestAllowStillChargesEveryAttempt pins the behaviour the anonymous-upload
// limiter relies on: there, there is no such thing as a failed attempt to
// throttle, and the resource being spent is the successful path.
func TestAllowStillChargesEveryAttempt(t *testing.T) {
	r := New(2, time.Hour)

	if !r.Allow("k") {
		t.Fatal("the first attempt should be within an allowance of 2")
	}
	if !r.Allow("k") {
		t.Fatal("the second attempt should be within an allowance of 2")
	}
	if r.Allow("k") {
		t.Fatal("Allow stopped charging for successful attempts")
	}
}

func TestZeroLimitDisables(t *testing.T) {
	for _, limit := range []int{0, -1} {
		r := New(limit, time.Hour)

		for i := range 1000 {
			r.Record("someone")
			if !r.Permitted("someone") {
				t.Fatalf("limit %d refused an attempt after %d records", limit, i+1)
			}
			if !r.Allow("someone") {
				t.Fatalf("limit %d refused Allow after %d records", limit, i+1)
			}
		}

	}
}

func TestTrackingCapacityEvictsAnOldKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const capacity = 65536
		r := New(1, time.Hour)
		r.Record("old")
		time.Sleep(time.Nanosecond)
		for i := range capacity - 1 {
			r.Record(fmt.Sprintf("client-%d", i))
		}
		if r.Permitted("old") {
			t.Fatal("old key was evicted before the limiter reached capacity")
		}

		r.Record("new")
		if !r.Permitted("old") || r.Permitted("new") {
			t.Fatal("at capacity, the limiter must accept the new key and evict the oldest key")
		}
	})
}
