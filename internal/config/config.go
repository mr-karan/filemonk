// Package config provides server configuration loading from HUML files and environment variables.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	stdmaps "maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/knadh/koanf/maps"
	huml "github.com/knadh/koanf/parsers/huml"
	env "github.com/knadh/koanf/providers/env/v2"
	file "github.com/knadh/koanf/providers/file"
	koanf "github.com/knadh/koanf/v2"
)

// AdminPasswordEnv is consumed by the bootstrap command, outside Config.
const AdminPasswordEnv = "FILEMONK_ADMIN_PASSWORD"

type Config struct {
	Server ServerConfig `koanf:"server"`

	Database DatabaseConfig `koanf:"database"`

	Auth AuthConfig `koanf:"auth"`

	RateLimit RateLimitConfig `koanf:"rate_limit"`

	Storage StorageConfig `koanf:"storage"`

	Log LogConfig `koanf:"log"`

	Features FeaturesConfig `koanf:"features"`

	// Settings holds the bootstrap half of the database-backed settings —
	// currently the key that the stored ones are encrypted under.
	Settings SettingsConfig `koanf:"settings"`

	Webhooks WebhooksConfig `koanf:"webhooks"`

	// origins records where a tracked key's value came from, so the System
	// section can say "environment" or "config file" about a secret whose
	// value it must never show. Populated by Load; see Origin.
	origins map[string]string

	// unknownKeys are the keys in the config file that set nothing.
	unknownKeys []UnknownKey
}

// UnknownKey is a config file key that no setting has. Known lists the names
// that are valid where it stands.
type UnknownKey struct {
	Path  string
	Known []string
}

// SettingsConfig holds what the settings service needs before it can read the
// database.
type SettingsConfig struct {
	// EncryptionKey is 32 bytes, base64-encoded, used to encrypt the storage
	// credentials, mail password and webhook signing secrets in the database
	// (AES-256-GCM). An instance that stores none of them never needs one.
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

type WebhooksConfig struct {
	// Enabled lets project admins send file and folder changes to other systems
	// (default false).
	Enabled bool `koanf:"enabled"`
	// AllowedRanges is a list of private CIDR blocks webhooks may reach, also
	// over plain HTTP. Private addresses are refused otherwise.
	AllowedRanges []string `koanf:"allowed_ranges"`
}

type ServerConfig struct {
	// Host to bind on (default "0.0.0.0")
	Host string `koanf:"host"`
	// Port to listen on (default 8080)
	Port int `koanf:"port"`
	// BaseURL is the externally reachable URL, used for share links, etc.
	BaseURL string `koanf:"base_url"`
	// AdditionalBaseURLs are other addresses browsers reach this instance at.
	// Sign-in and uploads work on each. Emailed and shared links use BaseURL.
	AdditionalBaseURLs []string `koanf:"additional_base_urls"`
	// ReadTimeout bounds HTTP request headers and ordinary bodies (default 30s).
	// Streamed uploads use it as an idle timeout and transfer-rate grace period.
	ReadTimeout time.Duration `koanf:"read_timeout"`
	// IdleTimeout for HTTP keep-alive connections (default 120s)
	IdleTimeout time.Duration `koanf:"idle_timeout"`
	// MaxRequestBodyBytes caps ordinary request bodies (default 1 MiB).
	// TUS, WebDAV, and upload endpoints use their route-specific limits so a
	// small global API-body limit cannot break resumable or mounted uploads.
	MaxRequestBodyBytes int64 `koanf:"max_request_body_bytes"`
	// TrustedProxies is a list of CIDR blocks whose X-Forwarded-For headers are trusted.
	TrustedProxies []string `koanf:"trusted_proxies"`
}

const defaultReadTimeout = 30 * time.Second

const DefaultS3Region = "us-east-1"

// ReadHeaderTimeout keeps request headers bounded when the body timeout is disabled.
func (c ServerConfig) ReadHeaderTimeout() time.Duration {
	if c.ReadTimeout == 0 {
		return defaultReadTimeout
	}
	return c.ReadTimeout
}

type DatabaseConfig struct {
	// URL is the full connection string, e.g. postgres://user:pass@host:5432/db
	URL string `koanf:"url"`
	// MaxConns is the maximum pool size (default 20)
	MaxConns int `koanf:"max_conns"`
	// AutoMigrate runs migrations on startup when true (default false)
	AutoMigrate bool `koanf:"auto_migrate"`
}

type AuthConfig struct {
	// JWTSecret is the HMAC secret for signing access tokens. Required.
	JWTSecret string `koanf:"jwt_secret"`
	// AccessTokenExpiry (default 15m)
	AccessTokenExpiry time.Duration `koanf:"access_token_expiry"`
	// RefreshTokenExpiry (default 7d)
	RefreshTokenExpiry time.Duration `koanf:"refresh_token_expiry"`
	// OIDC contains optional OAuth/OIDC provider configuration keyed by provider name.
	OIDC map[string]OIDCProviderConfig `koanf:"oidc"`
}

type OIDCProviderConfig struct {
	ClientID     string   `koanf:"client_id"`
	ClientSecret string   `koanf:"client_secret"`
	IssuerURL    string   `koanf:"issuer_url"`
	DisplayName  string   `koanf:"display_name"`
	Scopes       []string `koanf:"scopes"`
}

type StorageConfig struct {
	// DefaultBackend selects which backend is used when a project has no explicit setting ("local" or "s3")
	DefaultBackend string             `koanf:"default_backend"`
	Local          LocalStorageConfig `koanf:"local"`
	S3             S3StorageConfig    `koanf:"s3"`
}

type LocalStorageConfig struct {
	// RootDir is where the local backend keeps its files. Relative paths are
	// resolved against the working directory at startup and stored absolute,
	// because this value is written into storage_locations on first boot and a
	// path that means different things from different directories is not a
	// location.
	RootDir string `koanf:"root_dir"`
}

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
	Bucket          string `koanf:"bucket"`
	AccessKeyID     string `koanf:"access_key_id"`
	SecretAccessKey string `koanf:"secret_access_key"`
	// ForcePathStyle uses path-style addressing (required for MinIO)
	ForcePathStyle bool `koanf:"force_path_style"`
	// DisableSSL reaches a scheme-less endpoint over plain HTTP instead of
	// HTTPS (useful for local MinIO). Ignored when endpoint already has a scheme.
	DisableSSL bool `koanf:"disable_ssl"`
}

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

	SharePasswordFailures int           `koanf:"share_password_failures"`
	SharePasswordWindow   time.Duration `koanf:"share_password_window"`

	// AgentCalls bounds MCP tool calls and file transfers per access token
	// (default 120 per AgentCallWindow).
	AgentCalls int `koanf:"agent_calls"`
	// AgentCallWindow is how long the agent allowance lasts (default 1m).
	AgentCallWindow time.Duration `koanf:"agent_call_window"`
}

type LogConfig struct {
	// Level is one of "debug", "info", "warn", "error" (default "info")
	Level string `koanf:"level"`
	// Format is "json" or "text" (default "json")
	Format string `koanf:"format"`
}

type FeaturesConfig struct {
	// EnableRegistration allows new users to self-register (default false)
	EnableRegistration bool `koanf:"enable_registration"`
	// EnableOIDC enables OIDC/OAuth2 login (default false)
	EnableOIDC bool `koanf:"enable_oidc"`
	// EnableMetrics exposes a Prometheus /metrics endpoint (default true)
	EnableMetrics bool `koanf:"enable_metrics"`
	// MetricsPath is the path for the metrics endpoint (default "/metrics")
	MetricsPath string `koanf:"metrics_path"`
	// MetricsAddr, when set, serves metrics on their own listener (such as
	// "127.0.0.1:9100") and not on the public server. Empty keeps them on the
	// public server.
	MetricsAddr string `koanf:"metrics_addr"`
	// EnableMCP serves the MCP endpoint for AI agents at /mcp (default true).
	EnableMCP bool `koanf:"enable_mcp"`
}

// Defaults returns the built-in configuration without reading files or the environment.
func Defaults() (*Config, error) {
	k := koanf.New(".")
	if err := k.Load(defaultsProvider(), nil); err != nil {
		return nil, fmt.Errorf("failed to load defaults: %w", err)
	}
	return decode(k)
}

// Load reads configuration from an optional file and environment variables.
// Environment variables take precedence over the file.
// All variables must be prefixed with FILEMONK_ (e.g.
// FILEMONK_SERVER__PORT=9000).
func Load(configPath string) (*Config, error) {
	cfg, err := load(configPath)
	if err != nil {
		return nil, err
	}
	if err := validate(cfg); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}
	return cfg, nil
}

// LoadDatabase loads the migration command's configuration. The command only
// connects to PostgreSQL and needs no HTTP server identity or JWT secret.
func LoadDatabase(configPath string) (DatabaseConfig, error) {
	cfg, err := load(configPath)
	if err != nil {
		return DatabaseConfig{}, err
	}
	if cfg.Database.URL == "" {
		return DatabaseConfig{}, fmt.Errorf("invalid config: database.url is required")
	}
	return cfg.Database, nil
}

func load(configPath string) (*Config, error) {
	k := koanf.New(".")

	if err := k.Load(defaultsProvider(), nil); err != nil {
		return nil, fmt.Errorf("failed to load defaults: %w", err)
	}

	configType := reflect.TypeFor[Config]()
	loadedFile := ""
	if configPath != "" {
		if err := k.Load(file.Provider(configPath), huml.Parser()); err == nil {
			loadedFile = configPath
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("failed to load config file %q: %w", configPath, err)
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
	unknownFileKeys := findUnknownKeys(configType, "", k.Raw())

	// A double underscore marks each level of nesting: FILEMONK_SERVER__PORT
	// sets server.port.
	var unknown, listErrs []string
	if err := k.Load(env.Provider(".", env.Opt{
		Prefix: "FILEMONK_",
		TransformFunc: func(key, value string) (string, any) {
			if key == AdminPasswordEnv {
				return "", nil
			}
			parts := strings.Split(strings.ToLower(strings.TrimPrefix(key, "FILEMONK_")), "__")
			leaf, ok := configLeaf(configType, parts)
			if strings.Contains(key, ".") || !ok {
				unknown = append(unknown, key)
				return "", nil
			}
			if leaf.Kind() == reflect.Slice && leaf.Elem().Kind() == reflect.String {
				list, err := parseEnvList(value)
				if err != nil {
					listErrs = append(listErrs, fmt.Sprintf("%s: %v", key, err))
					return "", nil
				}
				return strings.Join(parts, "."), list
			}
			return strings.Join(parts, "."), value
		},
	}), nil); err != nil {
		return nil, fmt.Errorf("failed to load environment variables: %w", err)
	}
	if len(unknown) != 0 {
		slices.Sort(unknown)
		return nil, fmt.Errorf("unknown FileMonk environment variable(s): %s (use a double underscore between config levels)", strings.Join(unknown, ", "))
	}
	if len(listErrs) != 0 {
		return nil, fmt.Errorf("invalid list in environment: %s", strings.Join(listErrs, "; "))
	}

	cfg, err := decode(k)
	if err != nil {
		return nil, err
	}

	cfg.unknownKeys = unknownFileKeys
	cfg.origins = make(map[string]string, len(trackedKeys))
	for _, key := range trackedKeys {
		switch {
		case os.Getenv(envNameFor(key)) != "":
			cfg.origins[key] = "environment (" + envNameFor(key) + ")"
		case fromFile[key]:
			cfg.origins[key] = "config file (" + loadedFile + ")"
		}
	}

	return cfg, nil
}

// configLeaf reports the type of the config value at path, and whether path
// names a settable leaf at all.
func configLeaf(typ reflect.Type, path []string) (reflect.Type, bool) {
	if len(path) == 0 {
		return typ, typ.Kind() != reflect.Struct && typ.Kind() != reflect.Map
	}
	if path[0] == "" {
		return nil, false
	}
	switch typ.Kind() {
	case reflect.Struct:
		for field := range typ.Fields() {
			if field.Tag.Get("koanf") == path[0] {
				return configLeaf(field.Type, path[1:])
			}
		}
	case reflect.Map:
		// OIDC provider names come from the operator. Validate their fields.
		return configLeaf(typ.Elem(), path[1:])
	}
	return nil, false
}

// findUnknownKeys lists the keys in values that decode ignores for typ.
func findUnknownKeys(typ reflect.Type, prefix string, values map[string]any) []UnknownKey {
	fields := make(map[string]reflect.Type)
	switch typ.Kind() {
	case reflect.Struct:
		for field := range typ.Fields() {
			if name := field.Tag.Get("koanf"); name != "" {
				fields[name] = field.Type
			}
		}
	case reflect.Map:
		// OIDC provider names come from the operator. Check their fields.
		for name := range values {
			fields[name] = typ.Elem()
		}
	default:
		return nil
	}
	known := slices.Sorted(stdmaps.Keys(fields))

	var unknown []UnknownKey
	for _, key := range slices.Sorted(stdmaps.Keys(values)) {
		field, ok := fields[key]
		if !ok {
			// The decoder also accepts a name in another case, unless the
			// exact name is there too.
			if i := slices.IndexFunc(known, func(name string) bool { return strings.EqualFold(name, key) }); i >= 0 {
				_, exact := values[known[i]]
				field, ok = fields[known[i]], !exact
			}
		}
		if !ok {
			unknown = append(unknown, UnknownKey{Path: prefix + key, Known: known})
			continue
		}
		if section, isSection := values[key].(map[string]any); isSection {
			unknown = append(unknown, findUnknownKeys(field, prefix+key+".", section)...)
		}
	}
	return unknown
}

// parseEnvList reads a list from one environment variable, either as a JSON
// array or as comma-separated values. Left as a string, koanf would decode it
// into a one-element list holding the whole value.
func parseEnvList(value string) ([]string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return []string{}, nil
	}
	var list []string
	if strings.HasPrefix(value, "[") {
		if err := json.Unmarshal([]byte(value), &list); err != nil {
			return nil, fmt.Errorf("not a JSON array of strings")
		}
	} else {
		list = strings.Split(value, ",")
	}
	out := make([]string, 0, len(list))
	for _, item := range list {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out, nil
}

func decode(k *koanf.Koanf) (*Config, error) {
	var cfg Config
	if err := k.UnmarshalWithConf("", &cfg, koanf.UnmarshalConf{Tag: "koanf"}); err != nil {
		return nil, fmt.Errorf("failed to unmarshal config: %w", err)
	}

	// These bootstrap settings previously treated explicit empty or zero
	// values as absent. Keep that behavior without defining defaults twice.
	cfg.Auth.AccessTokenExpiry = valueOrDefault(cfg.Auth.AccessTokenExpiry, defaultAccessTokenExpiry)
	cfg.Auth.RefreshTokenExpiry = valueOrDefault(cfg.Auth.RefreshTokenExpiry, defaultRefreshTokenExpiry)
	cfg.Server.IdleTimeout = valueOrDefault(cfg.Server.IdleTimeout, defaultIdleTimeout)
	cfg.Storage.S3.Region = valueOrDefault(cfg.Storage.S3.Region, DefaultS3Region)
	cfg.Features.MetricsPath = valueOrDefault(cfg.Features.MetricsPath, defaultMetricsPath)

	return &cfg, nil
}

func valueOrDefault[T comparable](value, fallback T) T {
	var empty T
	if value == empty {
		return fallback
	}
	return value
}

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

func envNameFor(key string) string {
	return "FILEMONK_" + strings.ToUpper(strings.ReplaceAll(key, ".", "__"))
}

// Origin says where a tracked key's value came from, or "" when nothing set it.
func (c *Config) Origin(key string) string { return c.origins[key] }

// UnknownKeys lists the config file keys that were ignored.
func (c *Config) UnknownKeys() []UnknownKey { return c.unknownKeys }

// sampleJWTSecret is the value config.sample.huml ships with. It is refused
// rather than warned about: a warning scrolls past, and this one string is
// enough to impersonate anybody on the instance.
const sampleJWTSecret = "change-this-in-production"

// bindsOverlap reports whether two listen hosts on the same port collide. A
// wildcard host binds every address, so it overlaps any other host.
func bindsOverlap(a, b string) bool {
	wildcard := func(h string) bool { return h == "" || h == "0.0.0.0" || h == "::" }
	return a == b || wildcard(a) || wildcard(b)
}

func validate(cfg *Config) error {
	if cfg.Database.URL == "" {
		return fmt.Errorf("database.url is required")
	}
	if cfg.Auth.JWTSecret == "" {
		return fmt.Errorf("auth.jwt_secret is required")
	}

	// The sample secret is public. Anyone holding it can mint a token for any
	// account on the instance.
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
	base, err := url.Parse(cfg.Server.BaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return fmt.Errorf("server.base_url must be an absolute URL such as https://files.example.com, got %q", cfg.Server.BaseURL)
	}
	// url.Parse lowercases the scheme. Other code compares the text itself.
	cfg.Server.BaseURL = base.Scheme + cfg.Server.BaseURL[len(base.Scheme):]
	seen := map[string]bool{strings.ToLower(base.Scheme + "://" + withoutDefaultPort(base)): true}
	for _, raw := range cfg.Server.AdditionalBaseURLs {
		origin := strings.TrimSuffix(raw, "/")
		// CSRF and the SSO callback compare this text with what browsers and
		// identity providers send, so another spelling of it breaks sign-in.
		if !isBrowserOrigin(origin) {
			return fmt.Errorf("server.additional_base_urls entry %q must be written the way a browser sends it, "+
				"such as https://files.example.com or https://files.example.com:8443: lowercase, no path, "+
				"no default port, and international names in their xn-- form", raw)
		}
		// Cookie names and Secure flags are chosen once, from base_url.
		if !strings.HasPrefix(origin, strings.ToLower(base.Scheme)+"://") {
			return fmt.Errorf("server.additional_base_urls entry %q must use %s, like server.base_url", raw, base.Scheme)
		}
		if seen[origin] {
			return fmt.Errorf("server.additional_base_urls entry %q repeats server.base_url or another entry", raw)
		}
		seen[origin] = true
	}
	// The middleware drops what it cannot parse, so that a typo cannot widen
	// trust. It also means a typo trusts nothing, silently. Refuse it here.
	for _, block := range cfg.Server.TrustedProxies {
		if _, _, err := net.ParseCIDR(strings.TrimSpace(block)); err != nil {
			return fmt.Errorf("server.trusted_proxies entry %q is not a CIDR block such as 10.0.0.7/32", block)
		}
	}
	if cfg.Features.MetricsAddr != "" {
		host, port, err := net.SplitHostPort(cfg.Features.MetricsAddr)
		if err != nil || port == "" {
			return fmt.Errorf("features.metrics_addr must be host:port such as 127.0.0.1:9100, got %q", cfg.Features.MetricsAddr)
		}
		if port == strconv.Itoa(cfg.Server.Port) && bindsOverlap(host, cfg.Server.Host) {
			return fmt.Errorf("features.metrics_addr %q overlaps the public server on port %s; pick another port", cfg.Features.MetricsAddr, port)
		}
	}
	if cfg.Features.EnableOIDC {
		if err := validateOIDCProviders(cfg.Auth.OIDC); err != nil {
			return err
		}
	}
	return nil
}

var oidcProviderNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)

// A name whose last label starts with a digit is an IPv4 address to a browser.
var hostNamePattern = regexp.MustCompile(`^([a-z0-9_]([a-z0-9_-]*[a-z0-9_])?\.)*[a-z]([a-z0-9-]*[a-z0-9])?$`)

// isBrowserOrigin reports whether raw is exactly what a browser puts in an
// Origin header. It accepts the one valid spelling instead of listing bad ones.
func isBrowserOrigin(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return false
	}
	host := u.Hostname()
	if !hostNamePattern.MatchString(host) {
		addr, err := netip.ParseAddr(host)
		if err != nil || addr.Zone() != "" || addr.Is4In6() || addr.String() != host {
			return false
		}
		if addr.Is6() {
			host = "[" + host + "]"
		}
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
			return false
		}
		host += ":" + port
	}
	return raw == u.Scheme+"://"+host && withoutDefaultPort(u) == host
}

func withoutDefaultPort(u *url.URL) string {
	defaultPort := map[string]string{"http": ":80", "https": ":443"}[strings.ToLower(u.Scheme)]
	return strings.TrimSuffix(u.Host, defaultPort)
}

func validateOIDCProviders(providers map[string]OIDCProviderConfig) error {
	for _, name := range slices.Sorted(stdmaps.Keys(providers)) {
		p := providers[name]
		prefix := "auth.oidc." + name
		if !oidcProviderNamePattern.MatchString(name) {
			return fmt.Errorf("%s: provider name must match ^[a-z0-9][a-z0-9_-]{0,31}$", prefix)
		}
		if strings.TrimSpace(p.ClientID) == "" {
			return fmt.Errorf("%s.client_id is required", prefix)
		}
		if strings.TrimSpace(p.IssuerURL) == "" {
			if name == "github" || name == "google" {
				continue
			}
			return fmt.Errorf("%s.issuer_url is required", prefix)
		}
		if err := validateOIDCIssuerURL(prefix, p.IssuerURL); err != nil {
			return err
		}
	}
	return nil
}

func validateOIDCIssuerURL(prefix, raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("%s.issuer_url must be an absolute URL such as https://auth.example.com, got %q", prefix, raw)
	}
	if u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("%s.issuer_url must not contain a query or fragment, got %q", prefix, raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := strings.ToLower(u.Hostname())
		if host == "localhost" || host == "127.0.0.1" || host == "::1" {
			return nil
		}
		return fmt.Errorf("%s.issuer_url must use https unless the host is localhost, 127.0.0.1 or ::1, got %q", prefix, raw)
	default:
		return fmt.Errorf("%s.issuer_url must use https, got %q", prefix, raw)
	}
}

const (
	defaultAccessTokenExpiry  = 15 * time.Minute
	defaultRefreshTokenExpiry = 7 * 24 * time.Hour
	defaultIdleTimeout        = 120 * time.Second
	defaultMetricsPath        = "/metrics"
)

func defaultsProvider() koanf.Provider {
	return &mapProvider{m: map[string]interface{}{
		"rate_limit.password_reset_requests":       10,
		"rate_limit.password_reset_request_window": "5m",

		"server.host":                   "0.0.0.0",
		"server.port":                   8080,
		"server.read_timeout":           defaultReadTimeout,
		"server.idle_timeout":           defaultIdleTimeout,
		"auth.access_token_expiry":      defaultAccessTokenExpiry,
		"auth.refresh_token_expiry":     defaultRefreshTokenExpiry,
		"server.max_request_body_bytes": int64(1 << 20),
		"database.max_conns":            20,
		"database.auto_migrate":         false,

		"rate_limit.login_attempts":          10,
		"rate_limit.login_window":            "5m",
		"rate_limit.password_resets":         3,
		"rate_limit.password_reset_window":   "15m",
		"rate_limit.anonymous_uploads":       30,
		"rate_limit.anonymous_upload_window": "10m",
		"rate_limit.share_password_failures": 5,
		"rate_limit.share_password_window":   "1m",
		"rate_limit.agent_calls":             120,
		"rate_limit.agent_call_window":       "1m",
		"storage.default_backend":            "local",
		"storage.local.root_dir":             "data/storage",
		"storage.s3.region":                  DefaultS3Region,
		"log.level":                          "info",
		"log.format":                         "json",
		// Invite-only by default. An identity known only to the OIDC provider
		// cannot create an account on first sign-in.
		"features.enable_registration": false,
		"features.enable_metrics":      true,
		"features.metrics_path":        defaultMetricsPath,
		"features.metrics_addr":        "",
		"features.enable_mcp":          true,
		"webhooks.enabled":             false,
	}}
}

type mapProvider struct {
	m map[string]interface{}
}

// ReadBytes is unused; we use Read() with a nil parser.
func (m *mapProvider) ReadBytes() ([]byte, error) { return nil, nil }

// Read returns a nested map built from the flat dot-delimited defaults map.
// For example {"server.port": 8080} becomes {"server": {"port": 8080}}.
func (m *mapProvider) Read() (map[string]interface{}, error) {
	return maps.Unflatten(m.m, "."), nil
}
