package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/mr-karan/filemonk/internal/outbound"
)

func TestParseClient(t *testing.T) {
	const id = "https://app.example.com/client.json"
	for name, tt := range map[string]struct{ doc, refusal string }{
		"public":              {`{"client_id":"` + id + `","client_name":"App","redirect_uris":["https://app.example.com/cb"]}`, ""},
		"offers both methods": {`{"client_id":"` + id + `","client_name":"App","redirect_uris":["https://app.example.com/cb"],"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"],"grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`, ""},
		"another id":          {`{"client_id":"https://other.example.com/c","client_name":"App","redirect_uris":["https://app.example.com/cb"]}`, "another client ID"},
		"needs a key":         {`{"client_id":"` + id + `","client_name":"App","redirect_uris":["https://app.example.com/cb"],"token_endpoint_auth_method":"private_key_jwt"}`, "client authentication"},
		"secret":              {`{"client_id":"` + id + `","client_name":"App","redirect_uris":["https://app.example.com/cb"],"client_secret":"x"}`, "publishes a secret"},
		"no name":             {`{"client_id":"` + id + `","client_name":" \u202e","redirect_uris":["https://app.example.com/cb"]}`, "no name"},
		"no codes":            {`{"client_id":"` + id + `","client_name":"App","redirect_uris":["https://app.example.com/cb"],"grant_types":["client_credentials"]}`, "authorization codes"},
		"unsafe redirects":    {`{"client_id":"` + id + `","client_name":"App","redirect_uris":["http://app.example.com/cb","javascript:alert(1)","app://cb","https://a@app.example.com/","https://app.example.com/#x"]}`, "no redirect address"},
		"not JSON":            {`<html>`, "not valid JSON"},
	} {
		client, err := parseClient(id, []byte(tt.doc))
		if tt.refusal == "" {
			if err != nil || client.Name != "App" || client.Host() != "app.example.com" {
				t.Errorf("%s: %+v, %v", name, client, err)
			}
		} else if !errors.Is(err, ErrClient) || !strings.Contains(err.Error(), tt.refusal) {
			t.Errorf("%s: got %v, want %q", name, err, tt.refusal)
		}
	}
	if got := printable("Chat\u202eTPG\n" + strings.Repeat("x", 100)); got != "ChatTPG"+strings.Repeat("x", 53) {
		t.Errorf("name = %q", got)
	}
}

func TestRedirectMatching(t *testing.T) {
	client := &Client{RedirectURIs: []string{"https://app.example.com/cb", "http://127.0.0.1/callback", "http://localhost/callback"}}
	for raw, want := range map[string]bool{
		"https://app.example.com/cb":          true,
		"https://app.example.com/cb/":         false,
		"https://app.example.com:8443/cb":     false,
		"https://app.example.com/cb?x=1":      false,
		"https://app.example.com.evil.com/cb": false,
		"http://127.0.0.1:5123/callback":      true,
		"http://localhost:5123/callback":      true,
		"http://localhost:5123/other":         false,
		"http://localhost:5123/callback?x=1":  false,
		"https://localhost:5123/callback":     false,
		"http://[::1]:5123/callback":          false,
		"http://localhost.evil.com/callback":  false,
		"http://localhost@evil.com/callback":  false,
		"":                                    false,
	} {
		if got := client.Redirect(raw); got != want {
			t.Errorf("%q: %v", raw, got)
		}
	}
}

func TestLoadChecksTheAddress(t *testing.T) {
	clients := NewClients(nil, "https://files.example.com")
	for _, id := range []string{
		"", "app", "http://app.example.com/c", "https://app.example.com", "https://app.example.com/", "https://a:b@app.example.com/c",
		"https://app.example.com/c#x", "https://app.example.com/a/../c", "https://app.example.com/%2e%2e/c",
		"https://FILES.example.com/s/token", "https://files.example.com:8443/c", "https://127.0.0.1/c", "https://[::1]/c", "https://169.254.169.254/latest",
	} {
		if _, err := clients.Load(t.Context(), id); !errors.Is(err, ErrClient) {
			t.Errorf("%q: %v", id, err)
		}
	}
}

func TestLoadReadsOneDocument(t *testing.T) {
	var id string
	var hits int
	reply := func(w http.ResponseWriter) {}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if r.Header.Get("Accept") != "application/json" {
			t.Errorf("Accept = %q", r.Header.Get("Accept"))
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		reply(w)
	}))
	defer server.Close()
	id = server.URL + "/client.json"
	doc := `{"client_id":"` + id + `","client_name":"App","redirect_uris":["https://app.example.com/cb"]}`

	clients := NewClients(nil, "https://files.example.com")
	local := outbound.Network{Allowed: []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8")}}.Client("https", nil, time.Second)
	local.Transport.(*http.Transport).TLSClientConfig = server.Client().Transport.(*http.Transport).TLSClientConfig
	clients.http = local

	for name, answer := range map[string]func(http.ResponseWriter){
		"missing":  func(w http.ResponseWriter) { w.WriteHeader(http.StatusNotFound) },
		"created":  func(w http.ResponseWriter) { w.WriteHeader(http.StatusCreated); _, _ = w.Write([]byte(doc)) },
		"moved":    func(w http.ResponseWriter) { w.Header().Set("Location", "/other"); w.WriteHeader(http.StatusFound) },
		"too long": func(w http.ResponseWriter) { _, _ = w.Write([]byte(doc + strings.Repeat(" ", maxDocument))) },
		"web page": func(w http.ResponseWriter) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte(doc))
		},
	} {
		reply, hits = answer, 0
		if _, err := clients.Load(t.Context(), id); !errors.Is(err, ErrClient) || hits != 1 {
			t.Errorf("%s: %v after %d requests", name, err, hits)
		}
	}

	// Refusals are not remembered. A good answer is, unless it says no.
	reply = func(w http.ResponseWriter) { w.Header().Set("Cache-Control", "no-store"); _, _ = w.Write([]byte(doc)) }
	hits = 0
	for range 2 {
		if _, err := clients.Load(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	reply = func(w http.ResponseWriter) { _, _ = w.Write([]byte(doc)) }
	for range 3 {
		if _, err := clients.Load(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if hits != 3 {
		t.Errorf("%d requests, want 3", hits)
	}

	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	clients.cache = map[string]cachedClient{}
	if _, err := clients.Load(canceled, id); !errors.Is(err, context.Canceled) || errors.Is(err, ErrClient) {
		t.Errorf("canceled: %v", err)
	}
}

func TestCacheLife(t *testing.T) {
	for control, want := range map[string]time.Duration{
		"": defaultClientLife, "public, max-age=300": 5 * time.Minute, "max-age=0": 0, "no-cache": 0,
		"max-age=99999999999999999": maxClientLife, "max-age=x": defaultClientLife, "max-age=999999999": maxClientLife,
	} {
		if got := cacheLife(control); got != want {
			t.Errorf("%q: %v, want %v", control, got, want)
		}
	}
}

func TestVerifyChallenge(t *testing.T) {
	// The example of RFC 7636, appendix B.
	const verifier, challenge = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk", "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if !ValidChallenge(challenge) || !VerifyChallenge(challenge, verifier) {
		t.Error("the RFC example does not pass")
	}
	for _, bad := range []string{"", verifier[1:], verifier + "x", strings.Repeat("a", 129), verifier[:42] + " "} {
		if VerifyChallenge(challenge, bad) {
			t.Errorf("accepts %q", bad)
		}
	}
	for _, bad := range []string{"", verifier + "=", challenge[1:], challenge + "A", verifier[:20]} {
		if ValidChallenge(bad) {
			t.Errorf("accepts challenge %q", bad)
		}
	}
}

func TestLookAlikeHostsAreRefused(t *testing.T) {
	clients := NewClients(nil, "https://files.example.com")
	for _, host := range []string{
		"ch\u0430tgpt.com", "ch%D0%B0tgpt.com", "chatgpt.com\u2215oauth.example.net", "chatgpt\u200b.com", "\u202echatgpt.com",
		"files.example.com.", "\uff46iles.example.com", "files\u3002example.com", "files\u00ad.example.com", "FILES.example.com",
	} {
		if err := clients.checkID("https://" + host + "/client.json"); !errors.Is(err, ErrClient) {
			t.Errorf("client ID at %q: %v", host, err)
		}
	}
	for _, host := range []string{"ch\u0430tgpt.com", "chatgpt.com\u2215oauth.example.net", "chatgpt.com."} {
		if redirectURL("https://"+host+"/callback") != nil {
			t.Errorf("redirect to %q is accepted", host)
		}
	}
	for _, id := range []string{"https://xn--chtgpt-4nf.com/client.json", "https://app.example.com:8443/client.json"} {
		if err := clients.checkID(id); err != nil {
			t.Errorf("%s: %v", id, err)
		}
	}
	if redirectURL("http://[::1]:4000/callback") == nil {
		t.Error("the IPv6 loopback address is refused")
	}
}
