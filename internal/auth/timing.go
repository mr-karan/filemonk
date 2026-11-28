package auth

import "golang.org/x/crypto/bcrypt"

var dummyHash []byte

func init() {
	h, err := bcrypt.GenerateFromPassword([]byte("filemonk-timing-equaliser"), bcrypt.DefaultCost)
	if err != nil {
		panic("bcrypt: cannot generate the timing hash: " + err.Error())
	}
	dummyHash = h
}

// EqualiseLoginTiming prevents account enumeration by making an early
// rejection cost as much as a real bcrypt check. Call it on every login path
// that declines before bcrypt.
func EqualiseLoginTiming(password string) {
	_ = bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
}
