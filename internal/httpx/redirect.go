package httpx

import (
	"net/url"
	"strings"
)

// SafeNext sanitises a post-login redirect target. Only same-site absolute
// paths are honoured, so the parameter cannot be used for open redirects.
func SafeNext(next string) string {
	if next == "" {
		return "/"
	}

	// Backslashes are rejected outright. Browsers normalise "\" to "/" in a
	// Location header, so "/\evil.com" would leave here looking like a local
	// path and arrive as protocol-relative "//evil.com".
	if !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") || strings.Contains(next, `\`) {
		return "/"
	}

	u, err := url.Parse(next)
	if err != nil || u.Scheme != "" || u.Host != "" {
		return "/"
	}

	return u.RequestURI()
}
