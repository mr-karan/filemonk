package ratelimit

import (
	"fmt"
	"testing"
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

// TestWindowExpiry covers the allowance coming back.
func TestWindowExpiry(t *testing.T) {
	r := New(1, time.Nanosecond)

	r.Record("k")
	time.Sleep(time.Millisecond)
	if !r.Permitted("k") {
		t.Fatal("the allowance never came back after the window passed")
	}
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

// TestZeroLimitDisables covers the escape hatch.
//
// The limiter keys on client address, and an instance behind a proxy it does
// not trust sees one address for the whole internet — at which point the
// ceiling stops being a defence and locks out everybody. Setting
// auth.login_attempt_limit to 0 has to actually turn it off, including the
// counting: re-enabling should start clean rather than from a backlog of
// attempts nobody was being judged on.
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

		r.mu.Lock()
		tracked := len(r.counts)
		r.mu.Unlock()
		if tracked != 0 {
			t.Errorf("limit %d still tracked %d keys while disabled", limit, tracked)
		}
	}
}

func TestTrackedKeysAreBounded(t *testing.T) {
	r := New(1, time.Hour)
	for i := range maxTrackedKeys + 100 {
		r.Record(fmt.Sprintf("client-%d", i))
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if got := len(r.counts); got != maxTrackedKeys {
		t.Fatalf("tracked keys = %d, want cap %d", got, maxTrackedKeys)
	}
	if got := len(r.expiry); got != maxTrackedKeys {
		t.Fatalf("expiry heap = %d, want cap %d", got, maxTrackedKeys)
	}
}
