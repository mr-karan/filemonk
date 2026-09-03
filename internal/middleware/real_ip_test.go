package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestRealIPOnlyBelievesAProxy covers a header that anyone can set.
//
// chi's RealIP rewrites RemoteAddr from X-Forwarded-For for every request,
// without asking who sent it. On a deployment reachable directly that lets a
// caller pick a fresh client address on each request, which defeats anything
// keyed on it — the anonymous file-drop rate limiter most immediately, but also
// the address recorded in the audit log, which is what an abuse investigation
// would be reading.
func TestRealIPOnlyBelievesAProxy(t *testing.T) {
	seen := ""
	handler := RealIP([]string{"127.0.0.0/8", "10.0.0.0/8"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.RemoteAddr
	}))

	call := func(peer string, headers map[string]string) string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = peer
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		seen = ""
		handler.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}

	t.Run("a direct public caller cannot forge its address", func(t *testing.T) {
		got := call("203.0.113.9:44321", map[string]string{
			"X-Forwarded-For": "198.51.100.7",
		})

		if got != "203.0.113.9:44321" {
			t.Errorf("RemoteAddr = %q, want the real socket address — a caller "+
				"that can choose its own rate-limit key is not rate limited", got)
		}
	})

	t.Run("X-Real-IP is equally unbelievable from a direct caller", func(t *testing.T) {
		got := call("203.0.113.9:44321", map[string]string{
			"X-Real-IP": "198.51.100.7",
		})

		if got != "203.0.113.9:44321" {
			t.Errorf("RemoteAddr = %q, want the real socket address", got)
		}
	})

	t.Run("a loopback proxy is believed", func(t *testing.T) {
		got := call("127.0.0.1:8080", map[string]string{
			"X-Forwarded-For": "198.51.100.7",
		})

		if got != "198.51.100.7" {
			t.Errorf("RemoteAddr = %q, want the forwarded client — a reverse proxy "+
				"on localhost is the normal deployment and must still work", got)
		}
	})

	t.Run("a private-network proxy is believed", func(t *testing.T) {
		got := call("10.0.1.5:9000", map[string]string{
			"X-Forwarded-For": "198.51.100.7, 10.0.1.5",
		})

		// Leftmost is the original client as reported by the first proxy.
		if got != "198.51.100.7" {
			t.Errorf("RemoteAddr = %q, want the leftmost forwarded address", got)
		}
	})

	t.Run("garbage in the header is ignored rather than adopted", func(t *testing.T) {
		got := call("127.0.0.1:8080", map[string]string{
			"X-Forwarded-For": "not-an-ip",
		})

		if got != "127.0.0.1:8080" {
			t.Errorf("RemoteAddr = %q, want the peer address when the header is "+
				"unparseable", got)
		}
	})

	t.Run("no headers leaves the address alone", func(t *testing.T) {
		if got := call("203.0.113.9:44321", nil); got != "203.0.113.9:44321" {
			t.Errorf("RemoteAddr = %q, want it untouched", got)
		}
	})
}

// TestRealIPHonoursConfiguredProxies covers the case the default heuristic
// cannot: a reverse proxy on a public address.
//
// server.trusted_proxies existed in the config struct but nothing read it, so
// an operator who configured it got no effect and no warning.
func TestRealIPHonoursConfiguredProxies(t *testing.T) {
	seen := ""
	handler := RealIP([]string{"203.0.113.0/24"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.RemoteAddr
	}))

	call := func(peer string) string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = peer
		req.Header.Set("X-Forwarded-For", "198.51.100.7")
		seen = ""
		handler.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}

	t.Run("a configured proxy is believed even on a public address", func(t *testing.T) {
		if got := call("203.0.113.9:44321"); got != "198.51.100.7" {
			t.Errorf("RemoteAddr = %q, want the forwarded client", got)
		}
	})

	t.Run("an address outside the allowlist is not trusted", func(t *testing.T) {
		if got := call("127.0.0.1:8080"); got != "127.0.0.1:8080" {
			t.Errorf("RemoteAddr = %q, want a peer outside the allowlist ignored", got)
		}
	})

	t.Run("an unparseable entry does not become a wildcard", func(t *testing.T) {
		for _, peer := range []string{"203.0.113.9:44321", "10.0.1.5:9000", "127.0.0.1:8080"} {
			h := RealIP([]string{"not-a-cidr"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				seen = r.RemoteAddr
			}))

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = peer
			req.Header.Set("X-Forwarded-For", "198.51.100.7")
			seen = ""
			h.ServeHTTP(httptest.NewRecorder(), req)

			// A typo leaves an empty allowlist, which trusts nobody — including
			// the private and loopback peers an earlier version trusted by
			// default.
			if seen != peer {
				t.Errorf("peer %s: RemoteAddr = %q, want a typo to trust nothing", peer, seen)
			}
		}
	})
}

// TestRealIPResistsForgedChains covers the two ways a forwarding header can be
// turned against the thing reading it.
//
// Both were live: the first because the leftmost entry was taken as the client,
// the second because every private-network peer was trusted as a proxy by
// default.
func TestRealIPResistsForgedChains(t *testing.T) {
	seen := ""
	// A proxy at 10.0.0.7, and nothing else trusted.
	handler := RealIP([]string{"10.0.0.7/32"})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.RemoteAddr
	}))

	call := func(peer string, headers map[string]string) string {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.RemoteAddr = peer
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		seen = ""
		handler.ServeHTTP(httptest.NewRecorder(), req)
		return seen
	}

	t.Run("an appending proxy does not make the client's own header authoritative", func(t *testing.T) {
		// nginx's $proxy_add_x_forwarded_for appends the peer to whatever
		// arrived, so a client that sends X-Forwarded-For: 1.1.1.1 produces
		// this. The leftmost entry is the attacker's choice; the rightmost
		// untrusted one is who actually connected.
		got := call("10.0.0.7:9000", map[string]string{
			"X-Forwarded-For": "1.1.1.1, 198.51.100.20",
		})

		if got == "1.1.1.1" {
			t.Error("took the attacker-supplied leftmost address; every request " +
				"can then claim a different client and defeat rate limiting")
		}
		if got != "198.51.100.20" {
			t.Errorf("RemoteAddr = %q, want 198.51.100.20", got)
		}
	})

	t.Run("a longer chain still resolves to the last untrusted hop", func(t *testing.T) {
		got := call("10.0.0.7:9000", map[string]string{
			"X-Forwarded-For": "9.9.9.9, 198.51.100.20, 10.0.0.7",
		})

		if got != "198.51.100.20" {
			t.Errorf("RemoteAddr = %q, want 198.51.100.20", got)
		}
	})

	t.Run("a LAN client cannot forge its address", func(t *testing.T) {
		// The peer is on a private network but is not a configured proxy. An
		// earlier version trusted every private address, so anything sharing a
		// NAT with the server — an office network, a pod in the same cluster —
		// could pick a fresh identity per request.
		got := call("10.0.1.44:51000", map[string]string{
			"X-Forwarded-For": "203.0.113.77",
		})

		if got != "10.0.1.44:51000" {
			t.Errorf("RemoteAddr = %q, want the real LAN address", got)
		}
	})

	t.Run("X-Real-IP from a non-proxy is ignored", func(t *testing.T) {
		if got := call("10.0.1.44:51000", map[string]string{"X-Real-IP": "203.0.113.77"}); got != "10.0.1.44:51000" {
			t.Errorf("RemoteAddr = %q, want the real LAN address", got)
		}
	})

	t.Run("IPv4-mapped IPv6 and portless addresses do not slip through", func(t *testing.T) {
		// ::ffff:10.0.0.7 is the same host as 10.0.0.7; ParseIP normalises it,
		// so the allowlist must match either spelling.
		if got := call("[::ffff:10.0.0.7]:9000", map[string]string{"X-Forwarded-For": "198.51.100.20"}); got != "198.51.100.20" {
			t.Errorf("mapped IPv6 proxy: RemoteAddr = %q, want the forwarded client", got)
		}

		// An address with no port at all must not be mistaken for a trusted one.
		if got := call("203.0.113.9", map[string]string{"X-Forwarded-For": "198.51.100.20"}); got != "203.0.113.9" {
			t.Errorf("portless peer: RemoteAddr = %q, want it untouched", got)
		}
	})
}
