package web_test

import (
	"context"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/mr-karan/filemonk/internal/testutil"
)

func webTestEnv(t *testing.T) *testutil.TestEnv {
	t.Helper()
	if os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("set TEST_DATABASE_URL to run database-backed page tests")
	}
	return testutil.NewTestEnv(t)
}

func TestLoginPageRendersCurrentUploadPolicy(t *testing.T) {
	env := webTestEnv(t)
	admin := env.CreateUser("settings-admin@example.com", "Admin", true)
	original := env.Settings.Get()
	t.Cleanup(func() {
		if err := env.Settings.Save(context.Background(), original, admin.ID); err != nil {
			t.Errorf("restore upload policy: %v", err)
		}
	})

	for _, ext := range []string{".pdf", ".txt"} {
		settings := original
		settings.AllowedFileExtensions = []string{ext}
		if err := env.Settings.Save(t.Context(), settings, admin.ID); err != nil {
			t.Fatal(err)
		}

		res := env.Request(http.MethodGet, "/login", nil, "")
		if res.Code != http.StatusOK {
			t.Fatalf("login status = %d: %s", res.Code, res.Body.String())
		}
		if !strings.Contains(res.Body.String(), `"allowedExtensions":["`+ext+`"]`) {
			t.Errorf("login page did not render the current upload extension %q", ext)
		}
	}
}
