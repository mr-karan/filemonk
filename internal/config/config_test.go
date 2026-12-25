package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEnvironmentOverridesHUML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.huml")
	if err := os.WriteFile(path, []byte(`
database::
  url: "postgres://db/filemonk"
auth::
  jwt_secret: "a-secret-long-enough-to-pass-validation-32"
server::
  base_url: "https://files.example.com"
  port: 8081
`), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FILEMONK_SERVER__PORT", "9123")
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Server.Port != 9123 || cfg.Server.BaseURL != "https://files.example.com" || cfg.Database.URL != "postgres://db/filemonk" {
		t.Fatal("the environment must override only the keys it supplies")
	}
}

// TestEnvironmentVariablesActuallyApply covers configuration that silently did
// nothing.
//
// The environment transform discarded the value and returned nil, so every
// variable set its key to nothing: strings came out empty, numbers came out
// zero. Nothing failed — the server simply ran on defaults. Container
// deployments configure exclusively this way, so the compose stack could not
// reach its own database, and asking for a port produced a server listening on
// :0.
//
// A test that only checks the key mapping would have passed throughout. These
// assert the values arrive.
func TestEnvironmentVariablesActuallyApply(t *testing.T) {
	// Required for validation to pass; the point of the test is that these
	// arrive at all.
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "https://files.example.com")

	// One of each kind that goes through a different conversion.
	t.Setenv("FILEMONK_SERVER__PORT", "9123")
	t.Setenv("FILEMONK_STORAGE__DEFAULT_BACKEND", "s3")
	t.Setenv("FILEMONK_STORAGE__S3__BUCKET", "filemonk")
	t.Setenv("FILEMONK_STORAGE__S3__FORCE_PATH_STYLE", "true")
	t.Setenv("FILEMONK_DATABASE__AUTO_MIGRATE", "true")

	cfg, err := Load("")
	if err != nil {
		t.Fatalf("failed to load config from the environment: %v", err)
	}

	if cfg.Database.URL == "" {
		t.Error("database.url is empty — the value was dropped, and this is the " +
			"variable a container cannot start without")
	}
	if cfg.Server.Port != 9123 {
		t.Errorf("server.port = %d, want 9123 — a dropped number becomes zero, "+
			"which binds to a random port rather than failing", cfg.Server.Port)
	}
	if cfg.Server.BaseURL != "https://files.example.com" {
		t.Errorf("server.base_url = %q, want the configured value", cfg.Server.BaseURL)
	}
	if cfg.Storage.DefaultBackend != "s3" {
		t.Errorf("storage.default_backend = %q, want s3", cfg.Storage.DefaultBackend)
	}
	if cfg.Storage.S3.Bucket != "filemonk" {
		t.Errorf("storage.s3.bucket = %q, want filemonk", cfg.Storage.S3.Bucket)
	}
	if !cfg.Storage.S3.ForcePathStyle {
		t.Error("storage.s3.force_path_style is false — a dropped boolean reads " +
			"as off, and MinIO needs it on")
	}
	if !cfg.Database.AutoMigrate {
		t.Error("database.auto_migrate is false — the stack then starts against " +
			"an empty schema")
	}
}

// TestBaseURLIsRequired covers the CSRF middleware's dependency.
//
// With no base URL there is no origin to compare a request against, and the
// check used to be skipped for every origin — so a deployment that had not set
// it had no CSRF protection and no sign of it.
func TestBaseURLIsRequired(t *testing.T) {
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "")

	if _, err := Load(""); err == nil {
		t.Error("a missing base URL was accepted; CSRF protection is defined " +
			"against it and cannot function without one")
	}

	t.Setenv("FILEMONK_SERVER__BASE_URL", "files.example.com")
	if _, err := Load(""); err == nil {
		t.Error("a base URL with no scheme was accepted; it cannot be compared " +
			"against an Origin header")
	}
}

func TestBaseURLSchemeIsLowercased(t *testing.T) {
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "HTTPS://files.example.com/")

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://files.example.com/"; cfg.Server.BaseURL != want {
		t.Errorf("base_url = %q, want %q", cfg.Server.BaseURL, want)
	}
}

func TestUnknownEnvironmentVariablesAreRejected(t *testing.T) {
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "https://files.example.com")

	for _, name := range []string{
		"FILEMONK_AUTH_JWT_SECRET",
		"FILEMONK_STORAGE__S3__BUKET",
		"FILEMONK_SERVER",
		"FILEMONK_AUTH__OIDC__WORK__ISSUER",
	} {
		t.Run(name, func(t *testing.T) {
			const value = "do-not-echo-environment-value"
			t.Setenv(name, value)
			if _, err := Load(""); err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), value) {
				t.Fatal("Load must report the unknown variable name without its value")
			}
		})
	}
}

func TestEnvironmentAcceptsOIDCProviderAndBootstrapPassword(t *testing.T) {
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "https://files.example.com")
	t.Setenv("FILEMONK_AUTH__OIDC__WORK__ISSUER_URL", "https://provider.example.com")
	t.Setenv("FILEMONK_ADMIN_PASSWORD", "example-bootstrap-password")

	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Auth.OIDC["work"].IssuerURL != "https://provider.example.com" {
		t.Fatal("the OIDC provider from the environment was not loaded")
	}
}

func TestMetricsAddrIsValidated(t *testing.T) {
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "https://files.example.com")

	for _, tc := range []struct {
		addr string
		ok   bool
	}{
		{"", true},
		{"127.0.0.1:9100", true},
		{":9100", true},
		{"9100", false},
		{"0.0.0.0:8080", false},   // the public server's default address
		{"127.0.0.1:8080", false}, // overlaps the public wildcard bind
		{"127.0.0.1:", false},
	} {
		t.Run(tc.addr, func(t *testing.T) {
			t.Setenv("FILEMONK_FEATURES__METRICS_ADDR", tc.addr)
			cfg, err := Load("")
			if tc.ok && err != nil {
				t.Fatalf("metrics_addr %q was rejected: %v", tc.addr, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("metrics_addr %q was accepted", tc.addr)
			}
			if tc.ok && cfg.Features.MetricsAddr != tc.addr {
				t.Fatalf("metrics_addr = %q, want %q", cfg.Features.MetricsAddr, tc.addr)
			}
		})
	}
}

func TestTrustedProxiesFromEnvironment(t *testing.T) {
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "https://files.example.com")

	want := []string{"127.0.0.1/32", "10.0.0.7/32"}
	for _, value := range []string{
		`["127.0.0.1/32", "10.0.0.7/32"]`,
		"127.0.0.1/32, 10.0.0.7/32",
	} {
		t.Run(value, func(t *testing.T) {
			t.Setenv("FILEMONK_SERVER__TRUSTED_PROXIES", value)
			cfg, err := Load("")
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(cfg.Server.TrustedProxies, want) {
				t.Fatalf("trusted_proxies = %q, want %q", cfg.Server.TrustedProxies, want)
			}
		})
	}

	for _, value := range []string{`["10.0.0.7/32"`, "10.0.0.7", "not-a-cidr"} {
		t.Run("rejects "+value, func(t *testing.T) {
			t.Setenv("FILEMONK_SERVER__TRUSTED_PROXIES", value)
			if _, err := Load(""); err == nil {
				t.Fatalf("trusted_proxies %q was accepted", value)
			}
		})
	}
}

func TestOIDCProviderValidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		enableOIDC bool
		providers  map[string]OIDCProviderConfig
		wantOK     bool
		wantKey    string
	}{
		{
			name:       "bad provider name uppercase",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"BadName": {ClientID: "cid", IssuerURL: "https://auth.example.com"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.BadName",
		},
		{
			name:       "bad provider name leading hyphen",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"-bad": {ClientID: "cid", IssuerURL: "https://auth.example.com"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.-bad",
		},
		{
			name:       "bad provider name too long",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"a12345678901234567890123456789012": {ClientID: "cid", IssuerURL: "https://auth.example.com"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.a12345678901234567890123456789012",
		},
		{
			name:       "missing client_id",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"zitadel": {IssuerURL: "https://auth.example.com"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.zitadel.client_id",
		},
		{
			name:       "missing issuer_url for generic provider",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"zitadel": {ClientID: "cid"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.zitadel.issuer_url",
		},
		{
			name:       "non-absolute issuer_url",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"zitadel": {ClientID: "cid", IssuerURL: "auth.example.com"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.zitadel.issuer_url",
		},
		{
			name:       "http non-loopback issuer_url",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"zitadel": {ClientID: "cid", IssuerURL: "http://auth.example.com"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.zitadel.issuer_url",
		},
		{
			name:       "issuer_url with query",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"zitadel": {ClientID: "cid", IssuerURL: "https://auth.example.com?foo=bar"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.zitadel.issuer_url",
		},
		{
			name:       "issuer_url with fragment",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"zitadel": {ClientID: "cid", IssuerURL: "https://auth.example.com#frag"},
			},
			wantOK:  false,
			wantKey: "auth.oidc.zitadel.issuer_url",
		},
		{
			name:       "valid https provider",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"zitadel": {ClientID: "cid", IssuerURL: "https://auth.example.com", DisplayName: "Acme SSO"},
			},
			wantOK: true,
		},
		{
			name:       "valid loopback http providers",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"local_1": {ClientID: "cid", IssuerURL: "http://localhost:8080"},
				"local-2": {ClientID: "cid", IssuerURL: "http://127.0.0.1:9000"},
				"local3":  {ClientID: "cid", IssuerURL: "http://[::1]:9000"},
			},
			wantOK: true,
		},
		{
			name:       "built-in github and google without issuer_url",
			enableOIDC: true,
			providers: map[string]OIDCProviderConfig{
				"github": {ClientID: "cid"},
				"google": {ClientID: "cid"},
			},
			wantOK: true,
		},
		{
			name:       "invalid providers ignored when enable_oidc is false",
			enableOIDC: false,
			providers: map[string]OIDCProviderConfig{
				"BadName": {IssuerURL: "http://not-loopback.example.com?x=1"},
			},
			wantOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := Defaults()
			if err != nil {
				t.Fatal(err)
			}
			cfg.Database.URL = "postgres://u:p@db:5432/filemonk?sslmode=disable"
			cfg.Auth.JWTSecret = "a-secret-long-enough-to-pass-validation-32"
			cfg.Server.BaseURL = "https://files.example.com"
			cfg.Features.EnableOIDC = tc.enableOIDC
			cfg.Auth.OIDC = tc.providers

			err = validate(cfg)
			if tc.wantOK && err != nil {
				t.Fatalf("validate() unexpected error: %v", err)
			}
			if !tc.wantOK {
				if err == nil {
					t.Fatal("validate() accepted invalid OIDC configuration")
				}
				if tc.wantKey != "" && !strings.Contains(err.Error(), tc.wantKey) {
					t.Errorf("error %q does not name key %q", err.Error(), tc.wantKey)
				}
			}
		})
	}
}

func TestAdditionalBaseURLs(t *testing.T) {
	t.Setenv("FILEMONK_DATABASE__URL", "postgres://u:p@db:5432/filemonk?sslmode=disable")
	t.Setenv("FILEMONK_AUTH__JWT_SECRET", "a-secret-long-enough-to-pass-validation-32")
	t.Setenv("FILEMONK_SERVER__BASE_URL", "https://files.example.com")

	t.Setenv("FILEMONK_SERVER__ADDITIONAL_BASE_URLS", "https://files.example.net, https://files.example.org/")
	cfg, err := Load("")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"https://files.example.net", "https://files.example.org/"}; !slices.Equal(cfg.Server.AdditionalBaseURLs, want) {
		t.Fatalf("additional_base_urls = %q, want %q", cfg.Server.AdditionalBaseURLs, want)
	}

	for _, value := range []string{
		"files.example.net",
		"http://files.example.net",
		"https://files.example.net/path",
		"https://files.example.net//",
		"https://files.example.net?",
		"https://files.example.net#",
		"https://user@files.example.net",
		"https://files.example.net:443",
		"https://files.example.net:",
		"https://FILES.example.net",
		"https://files.example.com",
		"https://files.example.net,https://files.example.net/",
		"https://bücher.example.net",
		"https://files.example.net.",
		"https://files.example.net:0443",
		"https://files.example.net:08443",
		"https://files.example.net:0",
		"https://files.example.net:65536",
		"https://:443",
		"https://:8443",
		"https://127.1:8443",
		"https://0177.0.0.1:8443",
		"https://[0:0:0:0:0:0:0:1]:8443",
		"https://[2001:0db8::1]:8443",
		"https://[2001:DB8::1]:8443",
		"https://[::1%25eth0]:8443",
		"https://[::ffff:10.0.0.7]",
		"https://[::1]:443",
	} {
		t.Run("rejects "+value, func(t *testing.T) {
			t.Setenv("FILEMONK_SERVER__ADDITIONAL_BASE_URLS", value)
			if _, err := Load(""); err == nil {
				t.Fatalf("additional_base_urls %q was accepted", value)
			}
		})
	}

	for _, value := range []string{
		"https://files.example.net:8443", "https://xn--bcher-kva.example.net", "https://files_1.example.net", "https://files",
		"https://10.0.0.7", "https://[::1]", "https://[2001:db8::1]:8443",
	} {
		t.Run("accepts "+value, func(t *testing.T) {
			t.Setenv("FILEMONK_SERVER__ADDITIONAL_BASE_URLS", value)
			if _, err := Load(""); err != nil {
				t.Fatal(err)
			}
		})
	}
}
