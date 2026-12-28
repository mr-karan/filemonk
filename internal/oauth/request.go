package oauth

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
)

// Scopes an app can ask for. The person decides what it gets.
const (
	ScopeRead  = "files:read"
	ScopeWrite = "files:write"
)

// Scope returns the scopes of a connection, as OAuth writes them.
func Scope(readOnly bool) string {
	if readOnly {
		return ScopeRead
	}
	return ScopeRead + " " + ScopeWrite
}

// Error is a refusal that OAuth has a code for. An app may read it.
type Error struct{ Code, Description string }

func (e *Error) Error() string { return e.Description }

func refuse(code, description string) *Error { return &Error{Code: code, Description: description} }

// Request is an app asking a person for access.
type Request struct {
	Client      *Client
	RedirectURI string
	Challenge   string
	// Write says that the app asked to change files.
	Write bool

	state, issuer string
}

// ParseRequest checks what an app sent through the person's browser. Without a
// request, the app or its return address is not known, so nothing may be sent
// there. A request together with an *Error can be answered with that error.
func (c *Clients) ParseRequest(ctx context.Context, issuer, resource string, query url.Values) (*Request, error) {
	clientID, ok := single(query, "client_id")
	if !ok || clientID == "" {
		return nil, clientError("the link it sent you to is incomplete")
	}
	client, err := c.Load(ctx, clientID)
	if err != nil {
		return nil, err
	}
	redirect, ok := single(query, "redirect_uri")
	if !ok || !client.Redirect(redirect) {
		return nil, clientError("it asked to send you to an address it does not list")
	}
	req := &Request{Client: client, RedirectURI: redirect, issuer: issuer}
	state, ok := single(query, "state")
	if !ok {
		return req, refuse("invalid_request", "state is repeated")
	}
	req.state = state
	for _, values := range query {
		if len(values) > 1 {
			return req, refuse("invalid_request", "a parameter is repeated")
		}
	}
	if query.Get("response_type") != "code" {
		return req, refuse("unsupported_response_type", "response_type must be code")
	}
	if mode := query.Get("response_mode"); mode != "" && mode != "query" {
		return req, refuse("invalid_request", "response_mode must be query")
	}
	req.Challenge = query.Get("code_challenge")
	if query.Get("code_challenge_method") != "S256" || !ValidChallenge(req.Challenge) {
		return req, refuse("invalid_request", "a code_challenge with the method S256 is required")
	}
	if !ValidResource(query.Get("resource"), resource) {
		return req, refuse("invalid_target", "resource must be "+resource)
	}
	scopes := strings.Fields(query.Get("scope"))
	req.Write = slices.Contains(scopes, ScopeWrite) || !slices.Contains(scopes, ScopeRead)
	return req, nil
}

// ValidResource accepts a request that names no resource, because a token has
// only one place to be used.
func ValidResource(asked, resource string) bool {
	return asked == "" || asked == resource
}

func single(query url.Values, name string) (string, bool) {
	values := query[name]
	if len(values) > 1 {
		return "", false
	}
	return query.Get(name), true
}

// Grant is the address that takes the person back to the app with a code.
func (r *Request) Grant(code string) string {
	return r.answer(url.Values{"code": {code}})
}

// Refusal is the address that takes the person back to the app without access.
func (r *Request) Refusal(err error) string {
	refusal, ok := errors.AsType[*Error](err)
	if !ok {
		refusal = refuse("server_error", "FileMonk could not answer the request")
	}
	return r.answer(url.Values{"error": {refusal.Code}, "error_description": {refusal.Description}})
}

// ErrDenied means that the person said no.
var ErrDenied error = refuse("access_denied", "the user did not allow access")

func (r *Request) answer(params url.Values) string {
	params.Set("iss", r.issuer)
	if r.state != "" {
		params.Set("state", r.state)
	}
	// Client.Redirect accepted the address, so it parses.
	u, err := url.Parse(r.RedirectURI)
	if err != nil {
		return ""
	}
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += params.Encode()
	return u.String()
}
