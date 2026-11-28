package middleware

import (
	"net"
	"net/http"
	"strings"
)

// RealIP resolves the client address from forwarding headers, but only when
// the request actually came from a proxy.
//
// chi's RealIP rewrites RemoteAddr from X-Forwarded-For or X-Real-IP for every
// request, without asking who sent them. Those headers are attacker-controlled:
// on a deployment reachable directly, anyone can set X-Forwarded-For to a fresh
// value on each request and appear as a different client every time. Everything
// keyed on the client address — the anonymous file-drop rate limiter, audit
// entries, abuse investigation — is then reporting a number the caller chose.
//
// Forwarding headers are believed only when the immediate peer is a proxy this
// server was told to trust. A peer that is not is talking to us directly, so
// its socket address is the truth and its headers are not.
//
// Trusting private networks by default would let a client on a shared LAN or
// Kubernetes network forge its address.
//
// An operator running behind a proxy must name it. The cost of forgetting is
// that client addresses collapse to the proxy's, which is visible in the audit
// log and fixable; the cost of the other default is silent.
func RealIP(trustedProxies []string) func(http.Handler) http.Handler {
	nets := parseCIDRs(trustedProxies)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if addr := forwardedAddr(r, nets); addr != "" {
				r.RemoteAddr = addr
			}
			next.ServeHTTP(w, r)
		})
	}
}

// parseCIDRs turns configured blocks into matchers, ignoring unparseable
// entries. A typo must not silently widen trust, so anything that does not
// parse is dropped rather than treated as a wildcard.
func parseCIDRs(blocks []string) []*net.IPNet {
	var out []*net.IPNet
	for _, b := range blocks {
		_, n, err := net.ParseCIDR(strings.TrimSpace(b))
		if err != nil {
			continue
		}
		out = append(out, n)
	}
	return out
}

// forwardedAddr returns the address the proxy chain says the client has, or ""
// when there is no proxy worth believing.
//
// The list is walked from the right, skipping addresses that are themselves
// trusted proxies, and the first untrusted one wins. Taking the leftmost entry
// — the obvious reading of "the original client" — is a bypass: nginx's
// $proxy_add_x_forwarded_for *appends* the peer to whatever the client already
// sent, so a request arriving with `X-Forwarded-For: 1.1.1.1` leaves through
// the proxy as `1.1.1.1, <real client>`. The leftmost entry is then a value the
// attacker chose, and anything keyed on it — rate limits, audit records — is
// keyed on their input. Walking from the right stops at the last address the
// infrastructure itself vouched for.
func forwardedAddr(r *http.Request, trusted []*net.IPNet) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}

	ip := net.ParseIP(peer)
	if ip == nil || !isTrustedProxy(ip, trusted) {
		return ""
	}

	// X-Real-IP is set by the proxy itself and is not a list, so there is
	// nothing to walk — but it is only worth anything if the proxy overwrites
	// rather than passes through, which is the usual configuration. It is
	// consulted only when there is no forwarded chain to read.
	forwarded := parseForwardedFor(r.Header.Get("X-Forwarded-For"))
	if len(forwarded) == 0 {
		if v := strings.TrimSpace(r.Header.Get("X-Real-IP")); net.ParseIP(v) != nil {
			return v
		}
		return ""
	}

	for i := len(forwarded) - 1; i >= 0; i-- {
		if !isTrustedProxy(forwarded[i], trusted) {
			return forwarded[i].String()
		}
	}

	return forwarded[0].String()
}

func parseForwardedFor(header string) []net.IP {
	if header == "" {
		return nil
	}

	var out []net.IP
	for _, part := range strings.Split(header, ",") {
		if ip := net.ParseIP(strings.TrimSpace(part)); ip != nil {
			out = append(out, ip)
		}
	}
	return out
}

func isTrustedProxy(ip net.IP, trusted []*net.IPNet) bool {
	for _, n := range trusted {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}
