package auth

import "golang.org/x/crypto/bcrypt"

// dummyHash is a real bcrypt hash at the default cost, compared against when
// no account matches so that the work done is the same either way.
//
// Generated once at init rather than embedded as a literal, so it tracks
// bcrypt.DefaultCost if that ever changes.
var dummyHash []byte

func init() {
	h, err := bcrypt.GenerateFromPassword([]byte("filemonk-timing-equaliser"), bcrypt.DefaultCost)
	if err != nil {
		// Only fails on an invalid cost, which is a compile-time constant.
		panic("bcrypt: cannot generate the timing hash: " + err.Error())
	}
	dummyHash = h
}

// EqualiseLoginTiming spends the same CPU a real password check would.
//
// Both login paths returned immediately when no account matched, so a missing
// address answered in about a millisecond and a real one in about a hundred.
// That difference is measurable across the internet and turns the login form
// into an account-enumeration oracle — which matters more here than usual,
// because the addresses are a company's staff and confirming who has an
// account is the first half of a targeted phish.
//
// Call this on every path that declines before reaching bcrypt.
func EqualiseLoginTiming(password string) {
	_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
}
