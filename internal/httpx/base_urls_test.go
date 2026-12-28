package httpx

import (
	"net/http"
	"testing"
)

func TestBaseURLsUseLowerCaseHosts(t *testing.T) {
	urls := NewBaseURLs("HTTPS://Files.Example.com/", "https://Files.Example.net")
	if got := urls.Primary(); got != "https://files.example.com" {
		t.Errorf("primary: %s", got)
	}
	if got := urls.For(&http.Request{Host: "files.example.net"}); got != "https://files.example.net" {
		t.Errorf("additional: %s", got)
	}
}

func TestForMatchesTheHostTheRequestReached(t *testing.T) {
	const primary = "https://files.example.com"
	urls := NewBaseURLs(primary, "https://files.example.net", "https://[::1]", "https://files.example.org:8443/")
	for host, want := range map[string]string{
		"files.example.com":      primary,
		"files.example.net":      "https://files.example.net",
		"FILES.example.net:443":  "https://files.example.net",
		"files.example.net:8443": primary,
		"[::1]":                  "https://[::1]",
		"[::1]:443":              "https://[::1]",
		"files.example.org:8443": "https://files.example.org:8443",
		"files.example.org":      primary,
		"evil.example":           primary,
		"":                       primary,
	} {
		if got := urls.For(&http.Request{Host: host}); got != want {
			t.Errorf("Host %q gives %q, want %q", host, got, want)
		}
	}
}
