package e2e

import (
	"testing"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func speedConfig(string) func(*config.Config)                    { return func(*config.Config) {} }
func speedWebhook(*testing.T, *testutil.TestEnv, string, string) {}
