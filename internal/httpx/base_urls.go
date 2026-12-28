package httpx

import (
	"net/http"
	"net/url"
	"strings"
)

// BaseURLs holds every address the instance is served at.
type BaseURLs struct {
	primary string
	byHost  map[string]string
}

// NewBaseURLs takes server.base_url and server.additional_base_urls, which
// config validation has already checked.
func NewBaseURLs(primary string, additional ...string) BaseURLs {
	b := BaseURLs{primary: canonical(primary), byHost: make(map[string]string, len(additional))}
	for _, raw := range additional {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			b.byHost[hostKey(u.Host)] = canonical(raw)
		}
	}
	return b
}

// canonical writes the scheme and host in lower case, as clients do. Apps
// compare these addresses exactly.
func canonical(raw string) string {
	raw = strings.TrimRight(raw, "/")
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return raw
	}
	u.Host = strings.ToLower(u.Host)
	return u.String()
}

// Primary is the address used in links that leave the request, such as
// invitations and emails.
func (b BaseURLs) Primary() string { return b.primary }

// For returns the address r was sent to. The Host header is only matched
// against the configured addresses, so a forged one yields the primary.
func (b BaseURLs) For(r *http.Request) string {
	if base, ok := b.byHost[hostKey(r.Host)]; ok {
		return base
	}
	return b.primary
}

// hostKey drops a default port, which some proxies add to the Host header.
func hostKey(host string) string {
	host = strings.ToLower(host)
	for _, port := range []string{":80", ":443"} {
		if name, ok := strings.CutSuffix(host, port); ok {
			return name
		}
	}
	return host
}
