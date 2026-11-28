// Package config provides server configuration loading from HUML files and environment variables.
package config

import (
	"fmt"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	huml "github.com/knadh/koanf/parsers/huml"
	env "github.com/knadh/koanf/providers/env/v2"
	file "github.com/knadh/koanf/providers/file"
	koanf "github.com/knadh/koanf/v2"
)

// Config holds all server configuration.
type Config struct {
	// Server settings
	Server ServerConfig `koanf:"server"`

	// Database
	Database DatabaseConfig `koanf:"database"`

	// Auth / JWT
	Auth AuthConfig `koanf:"auth"`

	// RateLimit bounds how often one caller may attempt something.
	RateLimit RateLimitConfig `koanf:"rate_limit"`

	// Storage backends
	Storage StorageConfig `koanf:"storage"`

	// Logging
	Log LogConfig `koanf:"log"`

	// Feature flags
	Features FeaturesConfig `koanf:"features"`

	// Settings holds the bootstrap half of the database-backed settings —
	// currently the key that the stored ones are encrypted under.
	Settings SettingsConfig `koanf:"settings"`

	// origins records where a tracked key's value came from, so the System
	// section can say "environment" or "config file" about a secret whose
	// value it must never show. Populated by Load; see Origin.
	origins map[string]string
}

// SettingsConfig holds what the settings service needs before it can read the
// database.
type SettingsConfig struct {
	// EncryptionKey is 32 bytes, base64-encoded, used to encrypt stored
	// storage credentials (AES-256-GCM). Required only once a credential is
	// stored — an instance whose storage credentials all come from the
	// environment never needs one.
	//
	// It must live outside PostgreSQL and be backed up separately from the
	// database, because that separation is the entire protection: it covers
	// stolen dumps, read-only SQL compromise, leaked replicas and support
	// bundles, and nothing else.
	EncryptionKey string `koanf:"encryption_key"`
	// PreviousEncryptionKey is accepted for decryption but never for
	// encryption, so a key can be rotated without a flag day and a restored
	// backup still opens.
	PreviousEncryptionKey string `koanf:"previous_encryption_key"`
}

// ServerConfig holds HTTP server settings.
type ServerConfig struct {
	// Host to bind on (default "0.0.0.0")
	Host string `koanf:"host"`
	// Port to listen on (default 8080)
	Port int `koanf:"port"`
	// BaseURL is the externally reachable URL, used for share links, etc.
	BaseURL string `koanf:"base_url"`
	// ReadTimeout bounds HTTP request headers and ordinary bodies (default 30s).
	// Streamed uploads use it as an idle timeout and transfer-rate grace period.
	ReadTimeout time.Duration `koanf:"read_timeout"`
	// WriteTimeout is retained for config compatibility. Responses are streamed
	// and intentionally have no server-wide wall-clock deadline.
	WriteTimeout time.Duration `koanf:"write_timeout"`
	// IdleTimeout for HTTP keep-alive connections (default 120s)
	IdleTimeout time.Duration `koanf:"idle_timeout"`
	// MaxRequestBodyBytes caps ordinary request bodies (default 1 MiB).
	// TUS, WebDAV, and upload endpoints use their route-specific limits so a
	// small global API-body limit cannot break resumable or mounted uploads.
	MaxRequestBodyBytes int64 `koanf:"max_request_body_bytes"`
	// TrustedProxies is a list of CIDR blocks whose X-Forwarded-For headers are trusted.
	TrustedProxies []string `koanf:"trusted_proxies"`
}

// DatabaseConfig holds PostgreSQL connection settings.
type DatabaseConfig struct {
	// URL is the full connection string, e.g. postgres://user:pass@host:5432/db
	URL string `koanf:"url"`
	// MaxConns is the maximum pool size (default 20)
	MaxConns int `koanf:"max_conns"`
	// MigrationsDir is the path to SQL migration files (default "internal/database/migrations")
	MigrationsDir string `koanf:"migrations_dir"`
	// AutoMigrate runs migrations on startup when true (default false)
	AutoMigrate bool `koanf:"auto_migrate"`
}

// AuthConfig holds JWT and session settings.
type AuthConfig struct {
	// JWTSecret is the HMAC secret for signing access tokens. Required.
	JWTSecret string `koanf:"jwt_secret"`
	// AccessTokenExpiry (default 15m)
	AccessTokenExpiry time.Duration `koanf:"access_token_expiry"`
	// RefreshTokenExpiry (default 7d)
	RefreshTokenExpiry time.Duration `koanf:"refresh_token_expiry"`
	// PATPrefix is the plain-text prefix for personal access tokens (default "fm_pat_")
	PATPrefix string `koanf:"pat_prefix"`
	// OIDC contains optional OAuth/OIDC provider configuration keyed by provider name.
	OIDC map[string]OIDCProviderConfig `koanf:"oidc"`
}

// OIDCProviderConfig configures an OAuth or OIDC provider.
type OIDCProviderConfig struct {
	ClientID     string `koanf:"client_id"`
	ClientSecret string `koanf:"client_secret"`
	IssuerURL    string `koanf:"issuer_url"`
}

// StorageConfig configures storage backends.
type StorageConfig struct {
	// DefaultBackend selects which backend is used when a project has no explicit setting ("local" or "s3")
	DefaultBackend string `koanf:"default_backend"`
	// Local backend settings
	Local LocalStorageConfig `koanf:"local"`
	// S3 backend settings
	S3 S3StorageConfig `koanf:"s3"`
}

// LocalStorageConfig configures the local filesystem backend.
type LocalStorageConfig struct {
	// RootDir is where the local backend keeps its files. Relative paths are
	// resolved against the working directory at startup and stored absolute,
	// because this value is written into storage_locations on first boot and a
	// path that means different things from different directories is not a
	// location.
	RootDir string `koanf:"root_dir"`
	// BaseURL is used for generating download URLs for local files
	BaseURL string `koanf:"base_url"`
}

// S3StorageConfig configures an S3-compatible backend.
type S3StorageConfig struct {
	// Endpoint overrides the default AWS endpoint (used for MinIO / R2).
	// Leave empty for AWS so the region's own endpoint is used. A bare host is
	// accepted and gets a scheme from disable_ssl.
	Endpoint string `koanf:"endpoint"`
	// PublicEndpoint is where a browser reaches the store, when that differs
	// from where the server does — a container on a private network being the
	// usual case. Presigned URLs are signed against it. Leave empty when they
	// are the same.
	PublicEndpoint string `koanf:"public_endpoint"`
	// Region is the AWS region (default "us-east-1")
	Region string `koanf:"region"`
	// Bucket is the S3 bucket name. Required when default_backend = "s3".
	Bucket string `koanf:"bucket"`
	// AccessKeyID is the AWS access key
	AccessKeyID string `koanf:"access_key_id"`
	// SecretAccessKey is the AWS secret key
	SecretAccessKey string `koanf:"secret_access_key"`
	// ForcePathStyle uses path-style addressing (required for MinIO)
	ForcePathStyle bool `koanf:"force_path_style"`
	// DisableSSL reaches a scheme-less endpoint over plain HTTP instead of
	// HTTPS (useful for local MinIO). Ignored when endpoint already has a scheme.
	DisableSSL bool `koanf:"disable_ssl"`
	// PresignExpiry controls how long presigned download URLs are valid
	// (default 1h, capped at 7d because SigV4 refuses to honour more)
	PresignExpiry time.Duration `koanf:"presign_expiry"`
}

// LogConfig controls structured logging.
// RateLimitConfig bounds how often one caller may attempt something.
//
// Per-client limits use the address reported by
// middleware.ClientIPFromContext, which is only truthful when
// server.trusted_proxies names the proxies in front. Behind a load balancer
// that is not listed, every request looks like it came from the balancer: the
// whole instance shares one allowance, and a ceiling meant to stop one attacker
// locks out everybody.
//
// **Any limit set to zero turns that limiter off.** That escape hatch exists
// for exactly the situation above, and for deployments already rate-limited at
// the edge. Turning one off is rarely the right long-term answer and is often
// the right answer at three in the morning, so it must not require a new
// binary.
type RateLimitConfig struct {
	// LoginAttempts is how many *failed* sign-ins one client address may make
	// per LoginWindow (default 10). A successful sign-in never spends the
	// allowance, which is what lets this be sized for an address shared by a
	// whole office rather than by one person.
	LoginAttempts int `koanf:"login_attempts"`
	// LoginWindow is how long the sign-in allowance lasts (default 5m).
	LoginWindow time.Duration `koanf:"login_window"`

	// PasswordResetRequests bounds all reset requests per client address
	// (default 10 per PasswordResetRequestWindow).
	PasswordResetRequests int `koanf:"password_reset_requests"`
	// PasswordResetRequestWindow is how long the per-client allowance lasts (default 5m).
	PasswordResetRequestWindow time.Duration `koanf:"password_reset_request_window"`

	// PasswordResets bounds reset requests per account, not per caller
	// (default 3 per PasswordResetWindow). The cost of a reset falls on the
	// account's owner: without this, anyone who knows a colleague's address can
	// flood their mailbox and — because each new token retires the last — keep
	// them from ever holding a link that still works.
	PasswordResets int `koanf:"password_resets"`
	// PasswordResetWindow is how long the reset allowance lasts (default 15m).
	PasswordResetWindow time.Duration `koanf:"password_reset_window"`

	// AnonymousUploads bounds uploads through a public file-drop link, by link
	// and by address (default 30 per AnonymousUploadWindow). Unlike the others
	// this counts every attempt: there is no such thing as a failed anonymous
	// upload to throttle, and the resource being spent is the successful path.
	AnonymousUploads int `koanf:"anonymous_uploads"`
	// AnonymousUploadWindow is how long the file-drop allowance lasts
	// (default 10m).
	AnonymousUploadWindow time.Duration `koanf:"anonymous_upload_window"`
}

type LogConfig struct {
	// Level is one of "debug", "info", "warn", "error" (default "info")
	Level string `koanf:"level"`
	// Format is "json" or "text" (default "json")
	Format string `koanf:"format"`
}

// FeaturesConfig contains feature flags.
type FeaturesConfig struct {
	// EnableRegistration allows new users to self-register (default true)
	EnableRegistration bool `koanf:"enable_registration"`
	// EnableOIDC enables OIDC/OAuth2 login (default false)
	EnableOIDC bool `koanf:"enable_oidc"`
	// EnableMetrics exposes a Prometheus /metrics endpoint (default true)
	EnableMetrics bool `koanf:"enable_metrics"`
	// MetricsPath is the path for the metrics endpoint (default "/metrics")
	MetricsPath string `koanf:"metrics_path"`
}

// defaults sets sensible default values before loading from files/env.
func defaults(k *koanf.Koanf) {
	_ = k.Load(defaultsProvider(), nil)
}

// Load reads configuration from an optional file and environment variables.
// Environment variables take precedence over the file.
// All variables must be prefixed with FILEMONK_ (e.g. FILEMONK_SERVER_PORT=9000).
func Load(configPath string) (*Config, error) {
	k := koanf.New(".")

	// Apply built-in defaults first.
	defaults(k)

	// Load config file if it exists.
	loadedFile := ""
	if configPath != "" {
		if _, err := os.Stat(configPath); err == nil {
			if err := k.Load(file.Provider(configPath), huml.Parser()); err != nil {
				return nil, fmt.Errorf("failed to load config file %q: %w", configPath, err)
			}
			loadedFile = configPath
		}
	}

	// Note which tracked keys the file supplied, before the environment layer
	// makes the two indistinguishable. The System section reports the source of
	// a secret it is not allowed to show, and "where did this come from" is the
	// only useful thing it can say about one.
	fromFile := make(map[string]bool, len(trackedKeys))
	for _, key := range trackedKeys {
		fromFile[key] = k.Exists(key)
	}

	// Overlay environment variables: FILEMONK_SERVER__PORT sets server.port,
	// a doubled underscore marking each level of nesting.
	//
	// The value has to be returned along with the key. This discarded it and
	// returned nil, so every environment variable set its key to nothing —
	// strings became empty and numbers became zero. Container deployments,
	// which configure exclusively this way, silently ran on defaults: the
	// compose stack could not reach its own database, and setting a port
	// produced a server listening on :0.
	if err := k.Load(env.Provider(".", env.Opt{
		Prefix: "FILEMONK_",
		TransformFunc: func(key, value string) (string, any) {
			key = strings.ToLower(strings.TrimPrefix(key, "FILEMONK_"))
			key = strings.ReplaceAll(key, "__", ".")
			return key, value
		},
	}), nil); err != nil {
		return nil, fmt.Errorf("failed to load environment variables: %w", err)
	}

	var cfg Config
	if err := k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{Tag: "koanf"}); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	cfg.origins = make(map[string]string, len(trackedKeys))
	for _, key := range trackedKeys {
		switch {
		case os.Getenv(envNameFor(key)) != "":
			cfg.origins[key] = "environment (" + envNameFor(key) + ")"
		case fromFile[key]:
			cfg.origins[key] = "config file (" + loadedFile + ")"
		}
	}

	if err := validate(&cfg); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	return &cfg, nil
}

// ─── The System section ──────────────────────────────────────────────────────

// trackedKeys are the keys whose provenance the System section reports. All of
// them are secret or decide where a secret comes from; for everything else the
// value itself is shown, which says more than its source would.
var trackedKeys = []string{
	"auth.jwt_secret",
	"settings.encryption_key",
	"settings.previous_encryption_key",
	"storage.s3.secret_access_key",
	"database.url",
}

// envNameFor maps a config key to the environment variable that sets it.
func envNameFor(key string) string {
	return "FILEMONK_" + strings.ToUpper(strings.ReplaceAll(key, ".", "__"))
}

// Origin says where a tracked key's value came from, or "" when nothing set it.
func (c *Config) Origin(key string) string { return c.origins[key] }

// SystemInfo is the bootstrap configuration as an administrator may see it.
//
// Bootstrap values cannot move into the database — the database URL cannot be
// read from the database, and the JWT secret gates the session of the
// administrator who would edit it — but not being editable is no reason to be
// invisible, which is what prompted "why can't I see all the settings here".
//
// Every value in here has passed through redaction. Nothing that constructs a
// SystemItem may take a secret's value: secrets are reported as configured or
// not, plus where they came from.
type SystemInfo struct {
	Sections []SystemSection `json:"sections"`
}

// SystemSection groups related settings under a heading.
type SystemSection struct {
	Title string       `json:"title"`
	Note  string       `json:"note,omitempty"`
	Items []SystemItem `json:"items"`
}

// SystemItem is one setting. Value is display text and is never a secret.
type SystemItem struct {
	// Key is the config key, so an operator knows what to edit.
	Key   string `json:"key"`
	Label string `json:"label"`
	Value string `json:"value"`
	// Secret marks an item whose real value is deliberately withheld, so the
	// UI can say so rather than leaving "configured" looking like a value.
	Secret bool `json:"secret,omitempty"`
	// Source is where a secret came from — file or environment.
	Source string `json:"source,omitempty"`
}

// SystemInfo builds the read-only, redacted view of bootstrap configuration.
func (c *Config) SystemInfo() SystemInfo {
	return SystemInfo{Sections: []SystemSection{
		{
			Title: "Server",
			Items: []SystemItem{
				{Key: "server.host / server.port", Label: "Listen address", Value: fmt.Sprintf("%s:%d", c.Server.Host, c.Server.Port)},
				{Key: "server.base_url", Label: "Base URL", Value: c.Server.BaseURL},
				{Key: "server.trusted_proxies", Label: "Trusted proxies", Value: orNone(strings.Join(c.Server.TrustedProxies, ", "), "none — X-Forwarded-For is ignored")},
				{Key: "server.read_timeout", Label: "Read timeout", Value: c.Server.ReadTimeout.String()},
				{Key: "server.write_timeout", Label: "Write timeout", Value: c.Server.WriteTimeout.String()},
				{Key: "server.idle_timeout", Label: "Idle timeout", Value: c.Server.IdleTimeout.String()},
				{Key: "server.max_request_body_bytes", Label: "Max request body", Value: orNone(bytesOrEmpty(c.Server.MaxRequestBodyBytes), "unlimited")},
			},
		},
		{
			Title: "Database",
			Note:  "The connection string routinely carries a password, so only the scheme, host and database name are shown.",
			Items: []SystemItem{
				{Key: "database.url", Label: "Connection", Value: RedactDatabaseURL(c.Database.URL), Secret: true, Source: c.Origin("database.url")},
				{Key: "database.max_conns", Label: "Pool size", Value: strconv.Itoa(c.Database.MaxConns)},
				{Key: "database.auto_migrate", Label: "Migrate on start", Value: yesNo(c.Database.AutoMigrate)},
				{Key: "database.migrations_dir", Label: "Migrations", Value: c.Database.MigrationsDir},
			},
		},
		{
			Title: "Authentication",
			Items: []SystemItem{
				{Key: "auth.jwt_secret", Label: "JWT secret", Value: configuredOrNot(c.Auth.JWTSecret), Secret: true, Source: c.Origin("auth.jwt_secret")},
				{Key: "auth.access_token_expiry", Label: "Access token expiry", Value: c.Auth.AccessTokenExpiry.String()},
				{Key: "auth.refresh_token_expiry", Label: "Refresh token expiry", Value: c.Auth.RefreshTokenExpiry.String()},
				{Key: "auth.pat_prefix", Label: "Token prefix", Value: c.Auth.PATPrefix},
				{Key: "auth.oidc", Label: "OIDC providers", Value: orNone(strings.Join(c.oidcProviderNames(), ", "), "none configured")},
			},
		},
		{
			Title: "Credential encryption",
			Note:  "Storage credentials entered in the UI are encrypted with this key. Keep it out of the database backup, or it protects nothing.",
			Items: []SystemItem{
				{Key: "settings.encryption_key", Label: "Encryption key", Value: configuredOrNot(c.Settings.EncryptionKey), Secret: true, Source: c.Origin("settings.encryption_key")},
				{Key: "settings.previous_encryption_key", Label: "Previous key (accepted for decryption)", Value: configuredOrNot(c.Settings.PreviousEncryptionKey), Secret: true, Source: c.Origin("settings.previous_encryption_key")},
			},
		},
		{
			Title: "Storage bootstrap",
			Note:  "Seeded into the storage locations below on first start. After that the locations are what the server uses.",
			Items: []SystemItem{
				{Key: "storage.default_backend", Label: "Default backend", Value: c.Storage.DefaultBackend},
				{Key: "storage.local.root_dir", Label: "Local root", Value: c.Storage.Local.RootDir},
				{Key: "storage.s3.endpoint", Label: "S3 endpoint", Value: orNone(c.Storage.S3.Endpoint, "AWS default for the region")},
				{Key: "storage.s3.public_endpoint", Label: "S3 public endpoint", Value: orNone(c.Storage.S3.PublicEndpoint, "same as the endpoint")},
				{Key: "storage.s3.bucket", Label: "S3 bucket", Value: orNone(c.Storage.S3.Bucket, "not configured")},
				{Key: "storage.s3.region", Label: "S3 region", Value: c.Storage.S3.Region},
				{Key: "storage.s3.force_path_style", Label: "S3 addressing", Value: pathStyleLabel(c.Storage.S3.ForcePathStyle)},
				{Key: "storage.s3.presign_expiry", Label: "Presigned URL lifetime", Value: c.Storage.S3.PresignExpiry.String()},
				{Key: "storage.s3.secret_access_key", Label: "S3 static credentials", Value: configuredOrNot(c.Storage.S3.SecretAccessKey), Secret: true, Source: c.Origin("storage.s3.secret_access_key")},
			},
		},
		{
			Title: "Rate limits",
			Note: "Client addresses are only accurate when " +
				"server.trusted_proxies names the proxies in front. Zero turns a limiter off.",
			Items: []SystemItem{
				{Key: "rate_limit.login_attempts", Label: "Failed sign-ins",
					Value: rateLimitLabel(c.RateLimit.LoginAttempts, c.RateLimit.LoginWindow, "client address")},
				{Key: "rate_limit.password_reset_requests", Label: "Password reset requests",
					Value: rateLimitLabel(c.RateLimit.PasswordResetRequests, c.RateLimit.PasswordResetRequestWindow, "client address")},
				{Key: "rate_limit.password_resets", Label: "Password resets",
					Value: rateLimitLabel(c.RateLimit.PasswordResets, c.RateLimit.PasswordResetWindow, "account")},
				{Key: "rate_limit.anonymous_uploads", Label: "File-drop uploads",
					Value: rateLimitLabel(c.RateLimit.AnonymousUploads, c.RateLimit.AnonymousUploadWindow, "link and address")},
			},
		},
		{
			Title: "Logging",
			Items: []SystemItem{
				{Key: "log.level", Label: "Level", Value: c.Log.Level},
				{Key: "log.format", Label: "Format", Value: c.Log.Format},
			},
		},
		{
			Title: "Features",
			Items: []SystemItem{
				{Key: "features.enable_registration", Label: "Self-registration via OIDC", Value: yesNo(c.Features.EnableRegistration)},
				{Key: "features.enable_oidc", Label: "OIDC sign-in", Value: yesNo(c.Features.EnableOIDC)},
				{Key: "features.enable_metrics", Label: "Prometheus metrics", Value: yesNo(c.Features.EnableMetrics)},
				{Key: "features.metrics_path", Label: "Metrics path", Value: c.Features.MetricsPath},
			},
		},
	}}
}

// oidcProviderNames lists the configured providers. Names only — a client
// secret sits next to each one.
func (c *Config) oidcProviderNames() []string {
	names := make([]string, 0, len(c.Auth.OIDC))
	for name := range c.Auth.OIDC {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// RedactDatabaseURL reduces a connection string to scheme, host and database
// name.
//
// `postgres://user:hunter2@db:5432/filemonk?sslmode=disable` is the ordinary
// shape of this value, and it is enough to identify the server without handing
// the password to anyone who can open an admin page or a screenshot of one.
// Anything unparseable is reported as configured rather than echoed, because
// the parse failing says nothing about whether a password is in there.
func RedactDatabaseURL(raw string) string {
	if raw == "" {
		return "not configured"
	}

	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return "configured (not a URL this can safely summarise)"
	}

	out := u.Scheme + "://" + u.Host + u.Path
	if u.User != nil {
		// Name the account without its password: knowing which role the server
		// connects as is often the point of looking.
		out = u.Scheme + "://" + u.User.Username() + ":***@" + u.Host + u.Path
	}
	return out
}

func configuredOrNot(v string) string {
	if v == "" {
		return "not configured"
	}
	return "configured"
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func orNone(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func bytesOrEmpty(n int64) string {
	if n <= 0 {
		return ""
	}
	return strconv.FormatInt(n, 10) + " bytes"
}

func pathStyleLabel(forcePathStyle bool) string {
	if forcePathStyle {
		return "path-style"
	}
	return "virtual-hosted"
}

// sampleJWTSecret is the value config.sample.huml ships with. It is refused
// rather than warned about: a warning scrolls past, and this one string is
// enough to impersonate anybody on the instance.
const sampleJWTSecret = "change-this-in-production"

// validate checks required fields after all layers are applied.
func validate(cfg *Config) error {
	if cfg.Database.URL == "" {
		return fmt.Errorf("database.url is required")
	}
	if cfg.Auth.JWTSecret == "" {
		return fmt.Errorf("auth.jwt_secret is required")
	}

	// A placeholder is worse than an empty value, because an empty one stops
	// the server and a placeholder does not. Anyone holding this string can
	// mint a token for any account on the instance, and it ships in
	// config.sample.huml and docker-compose.yml — so it is public.
	//
	// The way this happens is not carelessness. The README documented
	// single-underscore environment variables, which do not map to anything;
	// an operator who set FILEMONK_AUTH_JWT_SECRET and saw the server start
	// had every reason to think it had taken effect, while the sample value
	// was still signing every session. Refusing here is what turns that into a
	// message instead of a silent compromise.
	if cfg.Auth.JWTSecret == sampleJWTSecret {
		return fmt.Errorf(
			"auth.jwt_secret is still the sample value from config.sample.huml, which is " +
				"published in this repository — anyone could sign a token for any account. " +
				"Generate one with `openssl rand -base64 48`. If you set it by environment " +
				"variable, note that each level of nesting takes a double underscore: " +
				"FILEMONK_AUTH__JWT_SECRET")
	}

	if len(cfg.Auth.JWTSecret) < 32 {
		return fmt.Errorf(
			"auth.jwt_secret is %d characters; use at least 32 so it cannot be brute-forced "+
				"(`openssl rand -base64 48`)", len(cfg.Auth.JWTSecret))
	}

	// Required because CSRF protection is defined against it: with no base URL
	// there is no origin to compare a request against, and the check would
	// silently pass everything. A security control that cannot function must
	// stop the server, not wave traffic through.
	if cfg.Server.BaseURL == "" {
		return fmt.Errorf("server.base_url is required (CSRF protection is enforced against it)")
	}
	if u, err := url.Parse(cfg.Server.BaseURL); err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("server.base_url must be an absolute URL such as https://files.example.com, got %q", cfg.Server.BaseURL)
	}
	return nil
}

// defaultsProvider returns a koanf provider loaded with built-in defaults.
func defaultsProvider() koanf.Provider {
	return &mapProvider{m: map[string]interface{}{
		"rate_limit.password_reset_requests":       10,
		"rate_limit.password_reset_request_window": "5m",

		"server.host":                        "0.0.0.0",
		"server.port":                        8080,
		"server.read_timeout":                "30s",
		"server.write_timeout":               "120s",
		"server.idle_timeout":                "120s",
		"server.max_request_body_bytes":      int64(1 << 20),
		"database.max_conns":                 20,
		"database.migrations_dir":            "internal/database/migrations",
		"database.auto_migrate":              false,
		"auth.access_token_expiry":           "15m",
		"auth.refresh_token_expiry":          "168h",
		"auth.pat_prefix":                    "fm_pat_",
		"rate_limit.login_attempts":          10,
		"rate_limit.login_window":            "5m",
		"rate_limit.password_resets":         3,
		"rate_limit.password_reset_window":   "15m",
		"rate_limit.anonymous_uploads":       30,
		"rate_limit.anonymous_upload_window": "10m",
		"storage.default_backend":            "local",
		"storage.local.root_dir":             "data/storage",
		"storage.s3.region":                  "us-east-1",
		"storage.s3.presign_expiry":          "1h",
		"log.level":                          "info",
		"log.format":                         "json",
		// Invite-only by default. This decides whether an identity the OIDC
		// provider vouches for, but this instance has never seen, may create
		// its own account on first sign-in. It defaulted to true, which meant
		// enabling OIDC also silently opened self-registration to anyone the
		// provider would authenticate.
		"features.enable_registration": false,
		"features.enable_metrics":      true,
		"features.metrics_path":        "/metrics",
	}}
}

// mapProvider is a simple koanf Provider that serves nested default values.
type mapProvider struct {
	m map[string]interface{}
}

// ReadBytes is unused; we use Read() with a nil parser.
func (m *mapProvider) ReadBytes() ([]byte, error) { return nil, nil }

// Read returns a nested map built from the flat dot-delimited defaults map.
// For example {"server.port": 8080} becomes {"server": {"port": 8080}}.
func (m *mapProvider) Read() (map[string]interface{}, error) {
	return nestedFromFlat(m.m), nil
}

// nestedFromFlat converts a flat map with dot-delimited keys into a nested map.
func nestedFromFlat(flat map[string]interface{}) map[string]interface{} {
	nested := make(map[string]interface{})
	for k, v := range flat {
		setNested(nested, strings.Split(k, "."), v)
	}
	return nested
}

func setNested(m map[string]interface{}, parts []string, v interface{}) {
	if len(parts) == 1 {
		m[parts[0]] = v
		return
	}
	sub, ok := m[parts[0]].(map[string]interface{})
	if !ok {
		sub = make(map[string]interface{})
		m[parts[0]] = sub
	}
	setNested(sub, parts[1:], v)
}

// rateLimitLabel renders one ceiling for the read-only system view.
//
// Zero is spelled out rather than shown as a number: "0" next to "failed
// sign-ins" reads as a lockout, which is the exact opposite of what it does.
func rateLimitLabel(limit int, window time.Duration, per string) string {
	if limit <= 0 {
		return "unlimited — this limiter is off"
	}
	return fmt.Sprintf("%d per %s, per %s", limit, window, per)
}
