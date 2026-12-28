// Package oauth holds the rules for apps that ask people for access to
// FileMonk. An app has no account here: its client ID is the address of a JSON
// document that describes it (OAuth Client ID Metadata Document).
package oauth

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/mr-karan/filemonk/internal/outbound"
)

const (
	fetchTimeout      = 5 * time.Second
	maxDocument       = 16 << 10
	maxURLLength      = 2048
	maxNameLength     = 60
	maxRedirectURIs   = 20
	maxCachedClients  = 256
	defaultClientLife = 5 * time.Minute
	maxClientLife     = time.Hour
)

// ErrClient means that an app did not describe itself in a way FileMonk
// accepts. The text around it is safe to show.
var ErrClient = errors.New("this app cannot be connected")

func clientError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrClient, fmt.Sprintf(format, args...))
}

// Reason is the part of an ErrClient error that says what is wrong.
func Reason(err error) string {
	return strings.TrimPrefix(err.Error(), ErrClient.Error()+": ")
}

// Client is an app as it describes itself. Only the host of ID is proven.
type Client struct {
	ID           string
	Name         string
	RedirectURIs []string
}

// Host is the part of the client ID that tells people who runs the app.
func (c *Client) Host() string { return Host(c.ID) }

// Host returns the host and port of an address.
func Host(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host
}

// Clients loads apps from their documents.
type Clients struct {
	http *http.Client
	// own is the hosts FileMonk is served at. A file stored here must not
	// describe an app.
	own []string

	mu    sync.Mutex
	cache map[string]cachedClient
}

type cachedClient struct {
	client  *Client
	expires time.Time
}

// NewClients loads documents from the public internet, unless transport says
// otherwise.
func NewClients(transport http.RoundTripper, baseURLs ...string) *Clients {
	client := outbound.Network{}.Client("https", nil, fetchTimeout)
	if transport != nil {
		client.Transport = transport
	}
	c := &Clients{
		http:  client,
		cache: make(map[string]cachedClient),
	}
	for _, raw := range baseURLs {
		if u, err := url.Parse(raw); err == nil {
			c.own = append(c.own, strings.TrimSuffix(strings.ToLower(u.Hostname()), "."))
		}
	}
	return c
}

// Load returns the app behind a client ID. An error wraps ErrClient when the
// app or the person's request is at fault.
func (c *Clients) Load(ctx context.Context, id string) (*Client, error) {
	if err := c.checkID(id); err != nil {
		return nil, err
	}
	c.mu.Lock()
	cached, ok := c.cache[id]
	c.mu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return cached.client, nil
	}
	client, life, err := c.fetch(ctx, id)
	if err != nil {
		return nil, err
	}
	c.remember(id, client, life)
	return client, nil
}

func (c *Clients) remember(id string, client *Client, life time.Duration) {
	if life <= 0 {
		return
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cache) >= maxCachedClients {
		for key, entry := range c.cache {
			if !now.Before(entry.expires) {
				delete(c.cache, key)
			}
		}
		if len(c.cache) >= maxCachedClients {
			clear(c.cache)
		}
	}
	c.cache[id] = cachedClient{client: client, expires: now.Add(life)}
}

// plainHost refuses hosts that can look like another one. People decide by the
// host, so an international name must arrive in the form that DNS uses (xn--).
// A dot at the end names the same server as the host without it.
func plainHost(u *url.URL) bool {
	host := u.Hostname()
	if strings.HasSuffix(host, ".") {
		return false
	}
	return strings.Trim(host, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789.-") == "" || host == "::1"
}

func (c *Clients) checkID(id string) error {
	u, err := url.Parse(id)
	switch {
	case err != nil || len(id) > maxURLLength || u.Scheme != "https" || u.Hostname() == "":
		return clientError("its client ID must be an https address")
	case !plainHost(u):
		return clientError("the host in its client ID must be plain letters, digits, dots, and hyphens")
	case u.User != nil || strings.Contains(id, "#"):
		return clientError("its client ID must not contain a password or a fragment")
	case u.Path == "" || u.Path == "/":
		return clientError("its client ID must have a path")
	case slices.Contains(c.own, strings.ToLower(u.Hostname())):
		return clientError("its client ID points to FileMonk itself")
	}
	for _, part := range strings.Split(u.Path, "/") {
		if part == "." || part == ".." {
			return clientError("its client ID must not contain . or ..")
		}
	}
	return nil
}

func (c *Clients) fetch(ctx context.Context, id string) (*Client, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, id, nil)
	if err != nil {
		return nil, 0, clientError("its client ID is not a usable address")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "FileMonk")
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, clientError("its description could not be loaded")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, clientError("its description could not be loaded (status %d)", resp.StatusCode)
	}
	kind, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	isJSON := kind == "application/json" || strings.HasPrefix(kind, "application/") && strings.HasSuffix(kind, "+json")
	if err != nil || !isJSON {
		return nil, 0, clientError("its description is not JSON")
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxDocument+1))
	if err != nil {
		return nil, 0, clientError("its description could not be loaded")
	}
	if len(body) > maxDocument {
		return nil, 0, clientError("its description is too long")
	}
	client, err := parseClient(id, body)
	return client, cacheLife(resp.Header.Get("Cache-Control")), err
}

type document struct {
	ClientID      string          `json:"client_id"`
	ClientName    string          `json:"client_name"`
	RedirectURIs  []string        `json:"redirect_uris"`
	GrantTypes    []string        `json:"grant_types"`
	ResponseTypes []string        `json:"response_types"`
	AuthMethod    string          `json:"token_endpoint_auth_method"`
	AuthMethods   []string        `json:"token_endpoint_auth_methods_supported"`
	ClientSecret  json.RawMessage `json:"client_secret"`
}

func parseClient(id string, body []byte) (*Client, error) {
	var doc document
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, clientError("its description is not valid JSON")
	}
	if doc.ClientID != id {
		return nil, clientError("its description belongs to another client ID")
	}
	if doc.ClientSecret != nil {
		return nil, clientError("its description publishes a secret")
	}
	methods := doc.AuthMethods
	if len(methods) == 0 {
		methods = []string{cmp.Or(doc.AuthMethod, "none")}
	}
	if !slices.Contains(methods, "none") {
		return nil, clientError("it needs a kind of client authentication that FileMonk does not offer")
	}
	if len(doc.GrantTypes) > 0 && !slices.Contains(doc.GrantTypes, "authorization_code") ||
		len(doc.ResponseTypes) > 0 && !slices.Contains(doc.ResponseTypes, "code") {
		return nil, clientError("it does not use authorization codes")
	}
	client := &Client{ID: id, Name: printable(doc.ClientName)}
	if client.Name == "" {
		return nil, clientError("its description has no name")
	}
	if len(doc.RedirectURIs) > maxRedirectURIs {
		return nil, clientError("its description has too many redirect addresses")
	}
	for _, raw := range doc.RedirectURIs {
		if u := redirectURL(raw); u != nil {
			client.RedirectURIs = append(client.RedirectURIs, raw)
		}
	}
	if len(client.RedirectURIs) == 0 {
		return nil, clientError("its description has no redirect address that FileMonk accepts")
	}
	return client, nil
}

// printable keeps a name that the app chose on one short line. Format
// characters could reverse or hide a part of it.
func printable(raw string) string {
	name := strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(raw, ""))
	if runes := []rune(name); len(runes) > maxNameLength {
		name = string(runes[:maxNameLength])
	}
	return strings.TrimSpace(name)
}

// redirectURL returns nil unless codes may be sent to raw: over https, or to a
// program on the person's own computer.
func redirectURL(raw string) *url.URL {
	u, err := url.Parse(raw)
	if err != nil || len(raw) > maxURLLength || u.Hostname() == "" || !plainHost(u) || u.User != nil || strings.Contains(raw, "#") {
		return nil
	}
	if u.Scheme == "https" || isLoopback(u) {
		return u
	}
	return nil
}

func isLoopback(u *url.URL) bool {
	switch u.Hostname() {
	case "localhost", "127.0.0.1", "::1":
		return u.Scheme == "http"
	}
	return false
}

// IsLoopback reports whether a code sent to raw stays on the person's own
// computer, where any program can claim to be the app.
func IsLoopback(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && isLoopback(u)
}

// Redirect reports whether the app listed raw. A program on the person's
// computer picks a free port each time, so its port is not compared.
func (c *Client) Redirect(raw string) bool {
	if slices.Contains(c.RedirectURIs, raw) {
		return true
	}
	asked := redirectURL(raw)
	if asked == nil || !isLoopback(asked) {
		return false
	}
	return slices.ContainsFunc(c.RedirectURIs, func(listed string) bool {
		u := redirectURL(listed)
		return u != nil && isLoopback(u) && u.Hostname() == asked.Hostname() &&
			u.EscapedPath() == asked.EscapedPath() && u.RawQuery == asked.RawQuery
	})
}

func cacheLife(control string) time.Duration {
	life := defaultClientLife
	for _, part := range strings.Split(strings.ToLower(control), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(part), "=")
		switch name {
		case "no-store", "no-cache":
			return 0
		case "max-age":
			if seconds, err := strconv.Atoi(strings.Trim(value, `"`)); err == nil && seconds >= 0 {
				life = min(time.Duration(min(seconds, int(maxClientLife/time.Second)))*time.Second, maxClientLife)
			}
		}
	}
	return life
}
