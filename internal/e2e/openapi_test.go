package e2e

import (
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"gopkg.in/yaml.v3"

	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/testutil"
)

func TestOpenAPIPathsMatchRouter(t *testing.T) {
	data, err := os.ReadFile("../../openapi.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		OpenAPI string                          `yaml:"openapi"`
		Paths   map[string]map[string]yaml.Node `yaml:"paths"`
	}
	if err := yaml.Unmarshal(data, &spec); err != nil {
		t.Fatalf("parse openapi.yaml: %v", err)
	}
	if !strings.HasPrefix(spec.OpenAPI, "3.1.") {
		t.Fatalf("expected OpenAPI 3.1, got %q", spec.OpenAPI)
	}

	documented := make(map[string]bool)
	for path, item := range spec.Paths {
		for key := range item {
			switch key {
			case "get", "put", "post", "delete", "options", "head", "patch", "trace":
				documented[strings.ToUpper(key)+" "+path] = true
			case "summary", "description", "parameters", "servers":
			default:
				if !strings.HasPrefix(key, "x-") {
					t.Errorf("unexpected OpenAPI path item field %q on %s", key, path)
				}
			}
		}
	}

	// Enable OIDC so the router also mounts its optional login and callback
	// routes. The built-in GitHub provider needs no discovery request.
	env := testutil.NewTestEnv(t, func(cfg *config.Config) {
		cfg.Features.EnableOIDC = true
		cfg.Auth.OIDC = map[string]config.OIDCProviderConfig{
			"github": {ClientID: "test-client", ClientSecret: "test-secret"},
		}
	})
	defer env.Close()

	if err := chi.Walk(env.Router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		path := strings.TrimSuffix(route, "/")
		if !strings.HasPrefix(path, "/api/v1/") && path != "/api/v1" {
			return nil
		}
		operation := method + " " + path
		if !documented[operation] {
			t.Errorf("registered route missing from openapi.yaml: %s", operation)
		}
		delete(documented, operation)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for operation := range documented {
		t.Errorf("openapi.yaml operation has no registered route: %s", operation)
	}
}
