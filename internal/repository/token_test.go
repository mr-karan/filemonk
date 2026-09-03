package repository

import (
	"testing"
)

func TestHashToken(t *testing.T) {
	tests := []struct {
		name  string
		token string
		want  int
	}{
		{
			name:  "standard token",
			token: "abc123",
			want:  64,
		},
		{
			name:  "empty token",
			token: "",
			want:  64,
		},
		{
			name:  "long token",
			token: "this-is-a-very-long-token-that-should-still-hash-to-64-characters",
			want:  64,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := HashToken(tt.token)
			if len(got) != tt.want {
				t.Errorf("HashToken() length = %d, want %d", len(got), tt.want)
			}
		})
	}
}

func TestHashToken_Deterministic(t *testing.T) {
	token := "test-token-123"
	hash1 := HashToken(token)
	hash2 := HashToken(token)

	if hash1 != hash2 {
		t.Errorf("HashToken() should be deterministic: got %q and %q", hash1, hash2)
	}
}

func TestHashToken_DifferentInputs(t *testing.T) {
	hash1 := HashToken("token1")
	hash2 := HashToken("token2")

	if hash1 == hash2 {
		t.Errorf("HashToken() should produce different hashes for different inputs")
	}
}
