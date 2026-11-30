// Package oidcfake provides an in-process OpenID Connect identity provider
// backed by httptest.Server for tests, using only the standard library.
package oidcfake

import (
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	primaryKID = "fake-primary-key"
	foreignKID = "fake-foreign-key"
)

var (
	keysOnce   sync.Once
	primaryKey *rsa.PrivateKey
	foreignKey *rsa.PrivateKey
	keysErr    error
)

func loadTestKeys(t testing.TB) (*rsa.PrivateKey, *rsa.PrivateKey) {
	t.Helper()
	keysOnce.Do(func() {
		primaryKey, keysErr = rsa.GenerateKey(rand.Reader, 2048)
		if keysErr != nil {
			return
		}
		foreignKey, keysErr = rsa.GenerateKey(rand.Reader, 2048)
	})
	if keysErr != nil {
		t.Fatalf("oidcfake: generate RSA keys: %v", keysErr)
	}
	return primaryKey, foreignKey
}

// Server is an in-process fake OpenID Connect provider.
type Server struct {
	Issuer       string
	ClientID     string
	ClientSecret string

	t          testing.TB
	srv        *httptest.Server
	key        *rsa.PrivateKey
	foreignKey *rsa.PrivateKey

	mu     sync.Mutex
	grants map[string]*grant
	tokens map[string]User
}

// User describes the claims returned by the fake provider.
type User struct {
	Subject       string
	Email         string
	Name          string
	EmailVerified any // nil omits the claim; true, false or "true"
}

type grant struct {
	redirectURI string
	challenge   string
	nonce       string
	user        User
	userInfo    User
	hasUserInfo bool
	mutate      func(claims map[string]any)
	foreignKey  bool
	used        bool
}

// Option customises an issued authorization code grant.
type Option func(*grant)

// WithIDTokenClaims mutates the ID token claims map just before signing.
func WithIDTokenClaims(mutate func(claims map[string]any)) Option {
	return func(g *grant) {
		g.mutate = mutate
	}
}

// WithUserInfo overrides the claims returned by /userinfo for the grant.
func WithUserInfo(u User) Option {
	return func(g *grant) {
		g.userInfo = u
		g.hasUserInfo = true
	}
}

// WithForeignKey signs the ID token with an RSA key absent from the JWKS.
func WithForeignKey() Option {
	return func(g *grant) {
		g.foreignKey = true
	}
}

// New starts a loopback fake OIDC provider and registers cleanup on t.
func New(t testing.TB) *Server {
	t.Helper()
	key, fKey := loadTestKeys(t)

	s := &Server{
		ClientID:     "fake-client-id",
		ClientSecret: "fake-client-secret",
		t:            t,
		key:          key,
		foreignKey:   fKey,
		grants:       make(map[string]*grant),
		tokens:       make(map[string]User),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", s.handleDiscovery)
	mux.HandleFunc("/keys", s.handleKeys)
	mux.HandleFunc("/token", s.handleToken)
	mux.HandleFunc("/userinfo", s.handleUserInfo)

	s.srv = httptest.NewServer(mux)
	s.Issuer = s.srv.URL
	t.Cleanup(s.srv.Close)
	return s
}

// Code plays the browser at the authorization endpoint. It fails the test unless
// authURL carries response_type=code, a scope containing openid, state, nonce
// and code_challenge_method=S256.
func (s *Server) Code(authURL string, u User, opts ...Option) string {
	s.t.Helper()

	parsed, err := url.Parse(authURL)
	if err != nil {
		s.t.Fatalf("oidcfake: parse authURL %q: %v", authURL, err)
	}
	q := parsed.Query()
	if got := q.Get("response_type"); got != "code" {
		s.t.Fatalf("oidcfake: response_type = %q, want code", got)
	}
	scopes := strings.Fields(q.Get("scope"))
	if !slices.Contains(scopes, "openid") {
		s.t.Fatalf("oidcfake: scope %q does not contain openid", q.Get("scope"))
	}
	if q.Get("state") == "" {
		s.t.Fatal("oidcfake: authURL is missing state")
	}
	nonce := q.Get("nonce")
	if nonce == "" {
		s.t.Fatal("oidcfake: authURL is missing nonce")
	}
	if got := q.Get("code_challenge_method"); got != "S256" {
		s.t.Fatalf("oidcfake: code_challenge_method = %q, want S256", got)
	}
	challenge := q.Get("code_challenge")
	if challenge == "" {
		s.t.Fatal("oidcfake: authURL is missing code_challenge")
	}
	redirectURI := q.Get("redirect_uri")
	if redirectURI == "" {
		s.t.Fatal("oidcfake: authURL is missing redirect_uri")
	}
	if clientID := q.Get("client_id"); clientID != s.ClientID {
		s.t.Fatalf("oidcfake: client_id = %q, want %q", clientID, s.ClientID)
	}

	g := &grant{
		redirectURI: redirectURI,
		challenge:   challenge,
		nonce:       nonce,
		user:        u,
		userInfo:    u,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(g)
		}
	}

	code := randomToken(s.t)
	s.mu.Lock()
	s.grants[code] = g
	s.mu.Unlock()
	return code
}

func (s *Server) handleDiscovery(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                s.Issuer,
		"authorization_endpoint":                s.Issuer + "/authorize",
		"token_endpoint":                        s.Issuer + "/token",
		"userinfo_endpoint":                     s.Issuer + "/userinfo",
		"jwks_uri":                              s.Issuer + "/keys",
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"code_challenge_methods_supported":      []string{"S256"},
	})
}

func (s *Server) handleKeys(w http.ResponseWriter, _ *http.Request) {
	pub := &s.key.PublicKey
	n := base64.RawURLEncoding.EncodeToString(pub.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes())
	writeJSON(w, http.StatusOK, map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA",
				"alg": "RS256",
				"use": "sig",
				"kid": primaryKID,
				"n":   n,
				"e":   e,
			},
		},
	})
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if !s.validClientAuth(r) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if r.FormValue("grant_type") != "authorization_code" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}

	code := r.FormValue("code")
	verifier := r.FormValue("code_verifier")
	redirectURI := r.FormValue("redirect_uri")

	s.mu.Lock()
	g, ok := s.grants[code]
	if !ok || g.used {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	if g.redirectURI != redirectURI {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	sum := sha256.Sum256([]byte(verifier))
	if verifier == "" || base64.RawURLEncoding.EncodeToString(sum[:]) != g.challenge {
		s.mu.Unlock()
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid_grant"})
		return
	}
	g.used = true
	accessToken := randomToken(s.t)
	s.tokens[accessToken] = g.userInfo
	s.mu.Unlock()

	now := time.Now().UTC()
	claims := map[string]any{
		"iss":   s.Issuer,
		"sub":   g.user.Subject,
		"aud":   s.ClientID,
		"iat":   now.Unix(),
		"exp":   now.Add(time.Hour).Unix(),
		"nonce": g.nonce,
	}
	if g.user.Email != "" {
		claims["email"] = g.user.Email
	}
	if g.user.Name != "" {
		claims["name"] = g.user.Name
	}
	if g.user.EmailVerified != nil {
		claims["email_verified"] = g.user.EmailVerified
	}
	if g.mutate != nil {
		g.mutate(claims)
	}

	key := s.key
	kid := primaryKID
	if g.foreignKey {
		key = s.foreignKey
		kid = foreignKID
	}

	idToken, err := signRS256(key, kid, claims)
	if err != nil {
		http.Error(w, "sign id_token failed", http.StatusInternalServerError)
		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": accessToken,
		"token_type":   "Bearer",
		"expires_in":   3600,
		"id_token":     idToken,
	})
}

func (s *Server) handleUserInfo(w http.ResponseWriter, r *http.Request) {
	authz := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(authz, "Bearer ")
	if !ok || token == "" {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	s.mu.Lock()
	u, exists := s.tokens[token]
	s.mu.Unlock()
	if !exists {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}

	body := map[string]any{
		"sub": u.Subject,
	}
	if u.Email != "" {
		body["email"] = u.Email
	}
	if u.Name != "" {
		body["name"] = u.Name
	}
	if u.EmailVerified != nil {
		body["email_verified"] = u.EmailVerified
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *Server) validClientAuth(r *http.Request) bool {
	if rawID, rawSecret, ok := r.BasicAuth(); ok {
		id, err1 := url.QueryUnescape(rawID)
		secret, err2 := url.QueryUnescape(rawSecret)
		if err1 == nil && err2 == nil && id == s.ClientID && secret == s.ClientSecret {
			return true
		}
		return rawID == s.ClientID && rawSecret == s.ClientSecret
	}
	return r.FormValue("client_id") == s.ClientID && r.FormValue("client_secret") == s.ClientSecret
}

func signRS256(key *rsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	headerJSON, err := json.Marshal(map[string]string{
		"alg": "RS256",
		"typ": "JWT",
		"kid": kid,
	})
	if err != nil {
		return "", err
	}
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := base64.RawURLEncoding.EncodeToString(headerJSON) + "." +
		base64.RawURLEncoding.EncodeToString(payloadJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", err
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

func randomToken(t testing.TB) string {
	t.Helper()
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("oidcfake: rand.Read: %v", err)
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
