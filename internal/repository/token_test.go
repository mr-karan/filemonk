package repository_test

import (
	"testing"

	"github.com/mr-karan/filemonk/internal/repository"
)

func TestHashTokenMatchesStoredSHA256(t *testing.T) {
	for _, tc := range []struct {
		token string
		want  string
	}{
		{"abc123", "6ca13d52ca70c883e0f0bb101e425a89e8624de51db2d2392593af6a84118090"},
		{"", "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		{"this-is-a-very-long-token-that-should-still-hash-to-64-characters", "7deb95b73f5b0de14212075d45758fd436d5b6e674667a2db4b2c003f29d75f3"},
	} {
		t.Run(tc.token, func(t *testing.T) {
			for range 2 {
				if got := repository.HashToken(tc.token); got != tc.want {
					t.Errorf("HashToken(%q) = %q, want %q", tc.token, got, tc.want)
				}
			}
		})
	}
}
