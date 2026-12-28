package testutil

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Apps that a test server knows. WebApp returns to its own site, and LocalApp
// to a program on the person's computer.
const (
	WebApp           = "https://app.example.com/client.json"
	WebAppRedirect   = "https://app.example.com/callback?from=filemonk"
	LocalApp         = "https://cli.example.com/client.json"
	LocalAppRedirect = "http://127.0.0.1:49152/callback"
)

// appDocuments stands in for the web servers of the apps.
type appDocuments struct{}

func (appDocuments) RoundTrip(r *http.Request) (*http.Response, error) {
	response := func(status int, body string) *http.Response {
		return &http.Response{
			StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(body)), Request: r,
		}
	}
	document := `{"client_id":%q,"client_name":%q,"redirect_uris":[%q],"token_endpoint_auth_method":"none"}`
	switch id := r.URL.String(); id {
	case WebApp:
		return response(http.StatusOK, fmt.Sprintf(document, id, "Example App", WebAppRedirect)), nil
	case LocalApp:
		return response(http.StatusOK, fmt.Sprintf(document, id, "Example CLI", "http://127.0.0.1/callback")), nil
	}
	return response(http.StatusNotFound, "{}"), nil
}
