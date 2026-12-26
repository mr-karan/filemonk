package e2e

import (
	"net/http"
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/model"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func speedConfig(mode string) func(*config.Config) {
	return func(cfg *config.Config) {
		if mode != "after-off" {
			withWebhooks(cfg)
		}
	}
}

func speedWebhook(t *testing.T, env *testutil.TestEnv, mode, token string) {
	if mode == "after-webhook" {
		env.AssertStatus(env.Request(http.MethodPost, "/api/v1/projects/speed/webhooks", map[string]any{
			"url": "https://example.com/hook", "event_types": model.FileEventTypes,
		}, token), http.StatusCreated)
	}
}
