package auth

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"

	"github.com/mr-karan/filemonk/internal/model"
)

func TestValidateAccessTokenRequiresHS256AndFileMonkIssuer(t *testing.T) {
	manager := NewJWTManager("test-secret-that-is-long-enough-for-a-unit-test", time.Minute, time.Hour)
	user := &model.User{ID: uuid.New(), Email: "test@example.com", Name: "Test"}
	valid, err := manager.GenerateAccessToken(user)
	if err != nil {
		t.Fatalf("GenerateAccessToken() error = %v", err)
	}
	if _, err := manager.ValidateAccessToken(valid); err != nil {
		t.Fatalf("ValidateAccessToken(valid) error = %v", err)
	}

	for _, tc := range []struct {
		name   string
		method jwt.SigningMethod
		issuer string
	}{
		{name: "different HMAC method", method: jwt.SigningMethodHS384, issuer: "filemonk"},
		{name: "different issuer", method: jwt.SigningMethodHS256, issuer: "another-service"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claims := Claims{UserID: user.ID, RegisteredClaims: jwt.RegisteredClaims{
				ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Minute)),
				Issuer:    tc.issuer,
			}}
			token, err := jwt.NewWithClaims(tc.method, claims).SignedString(manager.secret)
			if err != nil {
				t.Fatalf("SignedString() error = %v", err)
			}
			if _, err := manager.ValidateAccessToken(token); !errors.Is(err, ErrInvalidToken) {
				t.Fatalf("ValidateAccessToken() error = %v, want %v", err, ErrInvalidToken)
			}
		})
	}
}

func TestAccessTokenAllowsClockDifferenceBetweenReplicas(t *testing.T) {
	manager := NewJWTManager("test-secret-that-is-long-enough-for-a-unit-test", time.Minute, time.Hour)
	issued := time.Now().Round(0)
	token, err := manager.GenerateAccessToken(&model.User{ID: uuid.New()})
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name  string
		clock time.Duration
		want  error
	}{
		{name: "10 seconds behind", clock: -10 * time.Second},
		{name: "2 minutes behind", clock: -2 * time.Minute, want: ErrInvalidToken},
		{name: "before expiry", clock: 50 * time.Second},
		{name: "just after expiry", clock: 62 * time.Second, want: ErrInvalidToken},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				// The bubble's clock starts in the past. Sleeping sets it.
				time.Sleep(time.Until(issued.Add(tc.clock)))
				if _, err := manager.ValidateAccessToken(token); !errors.Is(err, tc.want) {
					t.Errorf("ValidateAccessToken() error = %v, want %v", err, tc.want)
				}
			})
		})
	}
}
