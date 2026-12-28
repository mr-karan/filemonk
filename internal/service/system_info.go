package service

import (
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mr-karan/filemonk/internal/config"
)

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

type SystemSection struct {
	Title string       `json:"title"`
	Note  string       `json:"note,omitempty"`
	Items []SystemItem `json:"items"`
}

// SystemItem is one setting. Value is display text and is never a secret.
type SystemItem struct {
	Key    string `json:"key"`
	Label  string `json:"label"`
	Value  string `json:"value"`
	Secret bool   `json:"secret,omitempty"`
	// Source is where a secret came from — file or environment.
	Source string `json:"source,omitempty"`
}

func DescribeSystem(c *config.Config) SystemInfo {
	return SystemInfo{Sections: []SystemSection{
		{
			Title: "Server",
			Items: []SystemItem{
				{Key: "server.host / server.port", Label: "Listen address", Value: fmt.Sprintf("%s:%d", c.Server.Host, c.Server.Port)},
				{Key: "server.base_url", Label: "Base URL", Value: c.Server.BaseURL},
				{Key: "server.additional_base_urls", Label: "Additional base URLs", Value: orNone(strings.Join(c.Server.AdditionalBaseURLs, ", "), "none")},
				{Key: "server.trusted_proxies", Label: "Trusted proxies", Value: orNone(strings.Join(c.Server.TrustedProxies, ", "), "none")},
				{Key: "server.read_timeout", Label: "Read timeout", Value: c.Server.ReadTimeout.String()},
				{Key: "server.idle_timeout", Label: "Idle timeout", Value: c.Server.IdleTimeout.String()},
				{Key: "server.max_request_body_bytes", Label: "Max request body", Value: orNone(bytesOrEmpty(c.Server.MaxRequestBodyBytes), "unlimited")},
			},
		},
		{
			Title: "Database",
			Items: []SystemItem{
				{Key: "database.url", Label: "Connection", Value: redactDatabaseURL(c.Database.URL), Secret: true, Source: c.Origin("database.url")},
				{Key: "database.max_conns", Label: "Pool size", Value: strconv.Itoa(c.Database.MaxConns)},
				{Key: "database.auto_migrate", Label: "Migrate on start", Value: yesNo(c.Database.AutoMigrate)},
			},
		},
		{
			Title: "Authentication",
			Items: []SystemItem{
				{Key: "auth.jwt_secret", Label: "JWT secret", Value: configuredOrNot(c.Auth.JWTSecret), Secret: true, Source: c.Origin("auth.jwt_secret")},
				{Key: "auth.access_token_expiry", Label: "Access token expiry", Value: c.Auth.AccessTokenExpiry.String()},
				{Key: "auth.refresh_token_expiry", Label: "Refresh token expiry", Value: c.Auth.RefreshTokenExpiry.String()},
				{Key: "auth.oidc", Label: "OIDC providers", Value: orNone(strings.Join(oidcProviderNames(c.Auth.OIDC), ", "), "none configured")},
			},
		},
		{
			Title: "Credential encryption",
			Note:  "Encrypts storage credentials, the SMTP password and webhook secrets. Keep it separate from database backups.",
			Items: []SystemItem{
				{Key: "settings.encryption_key", Label: "Encryption key", Value: configuredOrNot(c.Settings.EncryptionKey), Secret: true, Source: c.Origin("settings.encryption_key")},
				{Key: "settings.previous_encryption_key", Label: "Previous key (accepted for decryption)", Value: configuredOrNot(c.Settings.PreviousEncryptionKey), Secret: true, Source: c.Origin("settings.previous_encryption_key")},
			},
		},
		{
			Title: "Storage bootstrap",
			Note:  "Used on the first start only. After that, change it under Storage.",
			Items: []SystemItem{
				{Key: "storage.default_backend", Label: "Default backend", Value: c.Storage.DefaultBackend},
				{Key: "storage.local.root_dir", Label: "Local root", Value: c.Storage.Local.RootDir},
				{Key: "storage.s3.endpoint", Label: "S3 endpoint", Value: orNone(c.Storage.S3.Endpoint, "AWS default for the region")},
				{Key: "storage.s3.public_endpoint", Label: "S3 public endpoint", Value: orNone(c.Storage.S3.PublicEndpoint, "same as the endpoint")},
				{Key: "storage.s3.bucket", Label: "S3 bucket", Value: orNone(c.Storage.S3.Bucket, "not configured")},
				{Key: "storage.s3.region", Label: "S3 region", Value: c.Storage.S3.Region},
				{Key: "storage.s3.force_path_style", Label: "S3 addressing", Value: pathStyleLabel(c.Storage.S3.ForcePathStyle)},
				{Key: "storage.s3.secret_access_key", Label: "S3 static credentials", Value: configuredOrNot(c.Storage.S3.SecretAccessKey), Secret: true, Source: c.Origin("storage.s3.secret_access_key")},
			},
		},
		{
			Title: "Rate limits",
			Note:  "Behind a proxy, set server.trusted_proxies so these count people and not the proxy.",
			Items: []SystemItem{
				{Key: "rate_limit.login_attempts", Label: "Failed sign-ins",
					Value: rateLimitLabel(c.RateLimit.LoginAttempts, c.RateLimit.LoginWindow, "client address")},
				{Key: "rate_limit.password_reset_requests", Label: "Password reset requests",
					Value: rateLimitLabel(c.RateLimit.PasswordResetRequests, c.RateLimit.PasswordResetRequestWindow, "client address")},
				{Key: "rate_limit.password_resets", Label: "Password resets",
					Value: rateLimitLabel(c.RateLimit.PasswordResets, c.RateLimit.PasswordResetWindow, "account")},
				{Key: "rate_limit.anonymous_uploads", Label: "File-drop uploads",
					Value: rateLimitLabel(c.RateLimit.AnonymousUploads, c.RateLimit.AnonymousUploadWindow, "link and address")},
				{Key: "rate_limit.share_password_failures", Label: "Share link password failures",
					Value: rateLimitLabel(c.RateLimit.SharePasswordFailures, c.RateLimit.SharePasswordWindow, "link")},
				{Key: "rate_limit.agent_calls", Label: "Agent calls",
					Value: rateLimitLabel(c.RateLimit.AgentCalls, c.RateLimit.AgentCallWindow, "access token")},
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
				{Key: "features.metrics_addr", Label: "Metrics listener", Value: orNone(c.Features.MetricsAddr, "the public server")},
				{Key: "features.enable_mcp", Label: "Agent access (MCP)", Value: yesNo(c.Features.EnableMCP)},
			},
		},
		{
			Title: "Webhooks",
			Items: []SystemItem{
				{Key: "webhooks.enabled", Label: "Webhooks", Value: yesNo(c.Webhooks.Enabled)},
				{Key: "webhooks.allowed_ranges", Label: "Private ranges they may reach", Value: orNone(strings.Join(c.Webhooks.AllowedRanges, ", "), "none")},
			},
		},
	}}
}

// oidcProviderNames lists the configured providers. Names only — a client
// secret sits next to each one.
func oidcProviderNames(providers map[string]config.OIDCProviderConfig) []string {
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// redactDatabaseURL reduces a connection string to scheme, host and database
// name.
//
// `postgres://user:hunter2@db:5432/filemonk?sslmode=disable` is the ordinary
// shape of this value, and it is enough to identify the server without handing
// the password to anyone who can open an admin page or a screenshot of one.
// Anything unparseable is reported as configured rather than echoed, because
// the parse failing says nothing about whether a password is in there.
func redactDatabaseURL(raw string) string {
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

// rateLimitLabel renders one ceiling for the read-only system view.
//
// Zero is spelled out rather than shown as a number: "0" next to "failed
// sign-ins" reads as a lockout, which is the exact opposite of what it does.
func rateLimitLabel(limit int, window time.Duration, per string) string {
	if limit <= 0 {
		return "unlimited"
	}
	return fmt.Sprintf("%d per %s, per %s", limit, window, per)
}
