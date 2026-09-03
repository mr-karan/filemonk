package handler

import (
	"testing"
)

func TestGenerateRandomState(t *testing.T) {
	state1, err := generateRandomStateE()
	if err != nil {
		t.Fatalf("generateRandomStateE() error = %v", err)
	}
	state2, err := generateRandomStateE()
	if err != nil {
		t.Fatalf("generateRandomStateE() error = %v", err)
	}

	if state1 == "" {
		t.Error("generateRandomStateE() should not return empty string")
	}

	if len(state1) < 32 {
		t.Errorf("generateRandomStateE() should return at least 32 chars, got %d", len(state1))
	}

	if state1 == state2 {
		t.Error("generateRandomStateE() should produce different values each call")
	}
}

func TestGenerateRandomState_URLSafe(t *testing.T) {
	for i := 0; i < 100; i++ {
		state, err := generateRandomStateE()
		if err != nil {
			t.Fatalf("generateRandomStateE() error = %v", err)
		}
		for _, c := range state {
			if !isURLSafeBase64Char(c) {
				t.Errorf("generateRandomStateE() contains non-URL-safe char: %c in %s", c, state)
				return
			}
		}
	}
}

func isURLSafeBase64Char(c rune) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '-' || c == '_' || c == '='
}
