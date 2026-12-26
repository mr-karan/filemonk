package main

import (
	"bufio"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// A misspelt key leaves its setting on the default, so the server has to name
// it. It must still start: an old key in a working config file is harmless.
func TestUnknownConfigFileKeysAreLogged(t *testing.T) {
	misspelt := filepath.Join(t.TempDir(), "config.huml")
	if err := os.WriteFile(misspelt, []byte(`
server::
  Base_URL: "https://files.example.com"
  Port: 9001
  prot: 9002
auth::
  oidc::
    zitadel::
      client_id: "filemonk"
      isuer_url: "https://auth.example.com"
storge::
  default_backend: "s3"
`), 0600); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name, path string
		want       []string
	}{
		// The decoder accepts Base_URL. It ignores Port, because the default
		// for port matches exactly.
		{"misspelt", misspelt, []string{"auth.oidc.zitadel.isuer_url", "server.Port", "server.prot", "storge"}},
		{"sample", "../../config.sample.huml", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Nothing listens there, so run returns once the config is loaded.
			t.Setenv("FILEMONK_DATABASE__URL", "postgres://filemonk@127.0.0.1:1/filemonk?sslmode=disable")
			t.Setenv("FILEMONK_DATABASE__AUTO_MIGRATE", "false")
			t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")

			stdout, err := os.Create(filepath.Join(t.TempDir(), "stdout"))
			if err != nil {
				t.Fatal(err)
			}
			realStdout, realLogger, realPath := os.Stdout, slog.Default(), *configPath
			t.Cleanup(func() {
				os.Stdout, *configPath = realStdout, realPath
				slog.SetDefault(realLogger)
				_ = stdout.Close()
			})
			os.Stdout, *configPath = stdout, tc.path

			if err := run(); err == nil || !strings.Contains(err.Error(), "failed to connect to database") {
				t.Fatalf("run() = %v, want it to get as far as the database", err)
			}

			if _, err := stdout.Seek(0, 0); err != nil {
				t.Fatal(err)
			}
			var got []string
			for lines := bufio.NewScanner(stdout); lines.Scan(); {
				var line struct {
					Level, Key string
				}
				if err := json.Unmarshal(lines.Bytes(), &line); err != nil {
					t.Fatalf("log line %q: %v", lines.Text(), err)
				}
				if line.Level == "WARN" {
					got = append(got, line.Key)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("warned about %q, want %q", got, tc.want)
			}
		})
	}
}
