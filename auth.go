package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"html/template"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	_ "embed"
)

const (
	scope        = "mail"
	accessTTL    = time.Hour
	refreshTTL   = 90 * 24 * time.Hour
	refreshGrace = time.Minute
	codeTTL      = 5 * time.Minute
	loginTTL     = 10 * time.Minute
	maxClients   = 200
)

// Only the hosted Claude apps may receive an authorization code.
var allowedRedirects = []string{"https://claude.ai/api/mcp/auth_callback", "https://claude.com/api/mcp/auth_callback"}

type client struct {
	ID              string   `json:"client_id"`
	IssuedAt        int64    `json:"client_id_issued_at"`
	Secret          string   `json:"client_secret,omitempty"`
	SecretExpiresAt *int64   `json:"client_secret_expires_at,omitempty"`
	RedirectURIs    []string `json:"redirect_uris"`
	AuthMethod      string   `json:"token_endpoint_auth_method,omitempty"`
	GrantTypes      []string `json:"grant_types"`
	ResponseTypes   []string `json:"response_types"`
	Name            string   `json:"client_name,omitempty"`
}

type tokenRecord struct {
	Kind     string `json:"kind"`
	ClientID string `json:"clientId"`
	Exp      int64  `json:"exp"`
	Gen      string `json:"gen"`
}

type pending struct {
	clientID, redirectURI, state, challenge string
	exp                                     time.Time
}

type oauthError struct{ code, desc string }

func (e *oauthError) Error() string { return e.desc }

// authServer is an OAuth 2.1 authorization server for exactly one person.
type authServer struct {
	mu    sync.Mutex
	file  string
	state struct {
		Clients map[string]client      `json:"clients"`
		Tokens  map[string]tokenRecord `json:"tokens"`
	}
	logins, codes map[string]pending

	issuer, resource, loginHash string
	// gen changes with the login password, which invalidates every older token.
	gen string
}

func sha(s string) string {
	h := sha256.Sum256([]byte(s))
	return base64.RawURLEncoding.EncodeToString(h[:])
}

func randomToken() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func newAuthServer(stateDir, publicURL, loginHash string) (*authServer, error) {
	issuer := strings.TrimRight(publicURL, "/")
	a := &authServer{
		file: filepath.Join(stateDir, "oauth.json"), issuer: issuer, resource: issuer + "/mcp",
		loginHash: loginHash, gen: sha(loginHash)[:16], logins: map[string]pending{}, codes: map[string]pending{},
	}
	b, err := os.ReadFile(a.file)
	if err == nil {
		err = json.Unmarshal(b, &a.state)
	} else if errors.Is(err, os.ErrNotExist) {
		err = nil
	}
	if a.state.Clients == nil {
		a.state.Clients = map[string]client{}
	}
	if a.state.Tokens == nil {
		a.state.Tokens = map[string]tokenRecord{}
	}
	return a, err
}

// save must be called with the lock held.
func (a *authServer) save() error {
	now := time.Now().Unix()
	for k, t := range a.state.Tokens {
		if t.Exp < now || t.Gen != a.gen {
			delete(a.state.Tokens, k)
		}
	}
	b, err := json.Marshal(a.state)
	if err == nil {
		err = writeFileAtomic(a.file, b)
	}
	if err != nil {
		log.Printf("oauth state: %v", err)
	}
	return err
}

func (a *authServer) client(id string) (client, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	c, ok := a.state.Clients[id]
	return c, ok
}

func (a *authServer) lookup(token, kind string) (tokenRecord, bool) {
	t, ok := a.state.Tokens[sha(token)]
	return t, ok && t.Kind == kind && t.Exp >= time.Now().Unix() && t.Gen == a.gen
}

func (a *authServer) sameResource(r string) bool {
	return r == "" || strings.TrimRight(r, "/") == a.resource
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeOAuthError(w http.ResponseWriter, status int, code, desc string) {
	writeJSON(w, status, map[string]string{"error": code, "error_description": desc})
}

func (a *authServer) routes(mux *http.ServeMux) {
	cors := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Access-Control-Allow-Origin", "*")
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
				w.Header().Set("Access-Control-Allow-Headers", "Content-Type, Authorization, MCP-Protocol-Version")
				w.WriteHeader(http.StatusNoContent)
				return
			}
			h(w, r)
		}
	}
	post := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost {
				w.Header().Set("Allow", "POST")
				writeOAuthError(w, http.StatusMethodNotAllowed, "method_not_allowed", "Use POST")
				return
			}
			r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
			h(w, r)
		}
	}
	resourceMeta := cors(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"resource": a.resource, "authorization_servers": []string{a.issuer + "/"},
			"scopes_supported": []string{scope}, "resource_name": "iCloud Mail",
		})
	})
	serverMeta := cors(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			"issuer": a.issuer + "/", "authorization_endpoint": a.issuer + "/authorize", "token_endpoint": a.issuer + "/token",
			"registration_endpoint": a.issuer + "/register", "revocation_endpoint": a.issuer + "/revoke",
			"response_types_supported": []string{"code"}, "grant_types_supported": []string{"authorization_code", "refresh_token"},
			"code_challenge_methods_supported":           []string{"S256"},
			"token_endpoint_auth_methods_supported":      []string{"client_secret_post", "none"},
			"revocation_endpoint_auth_methods_supported": []string{"client_secret_post", "none"},
			"scopes_supported":                           []string{scope},
		})
	})
	mux.HandleFunc("/.well-known/oauth-protected-resource", resourceMeta)
	mux.HandleFunc("/.well-known/oauth-protected-resource/mcp", resourceMeta)
	mux.HandleFunc("/.well-known/oauth-authorization-server", serverMeta)
	mux.HandleFunc("/register", cors(limit(post(a.register), perIP(20, time.Hour))))
	mux.HandleFunc("/authorize", limit(a.authorize, perIP(100, 15*time.Minute)))
	mux.HandleFunc("/login", limit(post(a.login), perIP(8, 15*time.Minute), global(40, time.Hour)))
	mux.HandleFunc("/token", cors(limit(post(a.token), perIP(60, 15*time.Minute))))
	mux.HandleFunc("/revoke", cors(limit(post(a.revoke), perIP(60, 15*time.Minute))))
}

func (a *authServer) register(w http.ResponseWriter, r *http.Request) {
	var in client
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "Invalid JSON")
		return
	}
	bad := func(u string) bool { return !slices.Contains(allowedRedirects, u) }
	if len(in.RedirectURIs) == 0 || slices.ContainsFunc(in.RedirectURIs, bad) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client_metadata", "redirect_uri not allowed")
		return
	}
	// Keep only what the flow needs, not arbitrary caller-supplied metadata.
	c := client{
		ID: randomToken(), IssuedAt: time.Now().Unix(), RedirectURIs: in.RedirectURIs, AuthMethod: "none",
		GrantTypes: []string{"authorization_code", "refresh_token"}, ResponseTypes: []string{"code"},
	}
	if name := []rune(in.Name); len(name) > 0 {
		c.Name = string(name[:min(len(name), 80)])
	}
	if in.AuthMethod != "none" {
		never := int64(0)
		c.AuthMethod, c.Secret, c.SecretExpiresAt = "client_secret_post", randomToken(), &never
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.pruneClients()
	a.state.Clients[c.ID] = c
	if a.save() != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not save")
		return
	}
	writeJSON(w, http.StatusCreated, c)
}

// pruneClients drops the oldest registrations that never signed in.
func (a *authServer) pruneClients() {
	if len(a.state.Clients) < maxClients {
		return
	}
	used := map[string]bool{}
	for _, t := range a.state.Tokens {
		used[t.ClientID] = true
	}
	var idle []client
	for id, c := range a.state.Clients {
		if !used[id] {
			idle = append(idle, c)
		}
	}
	sort.Slice(idle, func(i, j int) bool { return idle[i].IssuedAt < idle[j].IssuedAt })
	for _, c := range idle[:min(len(idle), 50)] {
		delete(a.state.Clients, c.ID)
	}
}

func (a *authServer) authorize(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	c, ok := a.client(r.FormValue("client_id"))
	if !ok {
		writeOAuthError(w, http.StatusBadRequest, "invalid_client", "Invalid client_id")
		return
	}
	redirect := r.FormValue("redirect_uri")
	if redirect == "" && len(c.RedirectURIs) == 1 {
		redirect = c.RedirectURIs[0]
	}
	if !slices.Contains(c.RedirectURIs, redirect) {
		writeOAuthError(w, http.StatusBadRequest, "invalid_request", "Unregistered redirect_uri")
		return
	}
	// From here the redirect target is trusted, so errors go back to the app.
	fail := func(code, desc string) {
		sendBack(w, r, redirect, url.Values{"error": {code}, "error_description": {desc}}, r.FormValue("state"))
	}
	switch {
	case r.FormValue("response_type") != "code":
		fail("unsupported_response_type", "response_type must be code")
	case r.FormValue("code_challenge") == "" || r.FormValue("code_challenge_method") != "S256":
		fail("invalid_request", "PKCE with S256 is required")
	case !a.sameResource(r.FormValue("resource")):
		fail("invalid_target", "Unknown resource")
	default:
		id := randomToken()
		a.mu.Lock()
		prune(a.logins)
		a.logins[id] = pending{c.ID, redirect, r.FormValue("state"), r.FormValue("code_challenge"), time.Now().Add(loginTTL)}
		a.mu.Unlock()
		renderLogin(w, http.StatusOK, id, redirect)
	}
}

func prune(m map[string]pending) {
	now := time.Now()
	for k, p := range m {
		if p.exp.Before(now) {
			delete(m, k)
		}
	}
	if len(m) > 1000 {
		clear(m)
	}
}

func sendBack(w http.ResponseWriter, r *http.Request, redirect string, q url.Values, state string) {
	if state != "" {
		q.Set("state", state)
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	http.Redirect(w, r, redirect+"?"+q.Encode(), http.StatusFound)
}

//go:embed login.html
var loginHTML string
var loginPage = template.Must(template.New("login").Parse(loginHTML))

func renderLogin(w http.ResponseWriter, status int, id, redirect string) {
	u, _ := url.Parse(redirect)
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'; form-action 'self' https://claude.ai https://claude.com; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	loginPage.Execute(w, map[string]any{"ID": id, "Host": u.Hostname(), "Failed": status != http.StatusOK})
}

func (a *authServer) login(w http.ResponseWriter, r *http.Request) {
	id, password := r.PostFormValue("id"), r.PostFormValue("password")
	a.mu.Lock()
	p, ok := a.logins[id]
	a.mu.Unlock()
	if !ok || p.exp.Before(time.Now()) {
		http.Error(w, "This page expired. Go back to Claude and start again.", http.StatusBadRequest)
		return
	}
	if len(password) > 1024 || !verifyPassword(password, a.loginHash) {
		log.Print("login: wrong password")
		renderLogin(w, http.StatusUnauthorized, id, p.redirectURI)
		return
	}
	code := randomToken()
	a.mu.Lock()
	_, ok = a.logins[id] // checked again: one form yields one code
	delete(a.logins, id)
	if ok {
		prune(a.codes)
		p.exp = time.Now().Add(codeTTL)
		a.codes[sha(code)] = p
	}
	a.mu.Unlock()
	if !ok {
		http.Error(w, "This page was already used.", http.StatusBadRequest)
		return
	}
	log.Print("login: ok")
	sendBack(w, r, p.redirectURI, url.Values{"code": {code}}, p.state)
}

// authenticate checks the client credentials sent in the form body.
func (a *authServer) authenticate(w http.ResponseWriter, r *http.Request) (client, bool) {
	c, ok := a.client(r.PostFormValue("client_id"))
	if !ok || (c.Secret != "" && subtle.ConstantTimeCompare([]byte(c.Secret), []byte(r.PostFormValue("client_secret"))) != 1) {
		writeOAuthError(w, http.StatusUnauthorized, "invalid_client", "Invalid client credentials")
		return c, false
	}
	return c, true
}

func (a *authServer) token(w http.ResponseWriter, r *http.Request) {
	c, ok := a.authenticate(w, r)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var err error
	switch r.PostFormValue("grant_type") {
	case "authorization_code":
		err = a.redeemCode(c, r)
	case "refresh_token":
		err = a.rotateRefresh(c, r.PostFormValue("refresh_token"))
	default:
		err = &oauthError{"unsupported_grant_type", "Unsupported grant type"}
	}
	if oe := (*oauthError)(nil); errors.As(err, &oe) {
		writeOAuthError(w, http.StatusBadRequest, oe.code, oe.desc)
		return
	}
	access, refresh, now := randomToken(), randomToken(), time.Now()
	a.state.Tokens[sha(access)] = tokenRecord{"access", c.ID, now.Add(accessTTL).Unix(), a.gen}
	a.state.Tokens[sha(refresh)] = tokenRecord{"refresh", c.ID, now.Add(refreshTTL).Unix(), a.gen}
	if a.save() != nil {
		writeOAuthError(w, http.StatusInternalServerError, "server_error", "Could not save")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access, "token_type": "bearer", "expires_in": int(accessTTL.Seconds()), "refresh_token": refresh, "scope": scope,
	})
}

func (a *authServer) redeemCode(c client, r *http.Request) error {
	key := sha(r.PostFormValue("code"))
	p, ok := a.codes[key]
	if !ok || p.exp.Before(time.Now()) || p.clientID != c.ID {
		return &oauthError{"invalid_grant", "Invalid authorization code"}
	}
	if subtle.ConstantTimeCompare([]byte(sha(r.PostFormValue("code_verifier"))), []byte(p.challenge)) != 1 {
		return &oauthError{"invalid_grant", "code_verifier does not match the challenge"}
	}
	delete(a.codes, key)
	if u := r.PostFormValue("redirect_uri"); u != "" && u != p.redirectURI {
		return &oauthError{"invalid_grant", "redirect_uri mismatch"}
	}
	if !a.sameResource(r.PostFormValue("resource")) {
		return &oauthError{"invalid_target", "Unknown resource"}
	}
	return nil
}

func (a *authServer) rotateRefresh(c client, token string) error {
	t, ok := a.lookup(token, "refresh")
	if !ok || t.ClientID != c.ID {
		return &oauthError{"invalid_grant", "Invalid refresh token"}
	}
	// A short grace, so a lost response doesn't force a new sign-in.
	t.Exp = min(t.Exp, time.Now().Add(refreshGrace).Unix())
	a.state.Tokens[sha(token)] = t
	return nil
}

func (a *authServer) revoke(w http.ResponseWriter, r *http.Request) {
	c, ok := a.authenticate(w, r)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	key := sha(r.PostFormValue("token"))
	if t, ok := a.state.Tokens[key]; ok && t.ClientID == c.ID {
		delete(a.state.Tokens, key)
		a.save()
	}
	writeJSON(w, http.StatusOK, struct{}{})
}

// protect lets a request through only with a valid access token.
func (a *authServer) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
		a.mu.Lock()
		_, ok := a.lookup(strings.TrimSpace(token), "access")
		a.mu.Unlock()
		if !ok || !strings.EqualFold(scheme, "bearer") {
			w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", error_description="Missing or invalid access token", scope="`+scope+
				`", resource_metadata="`+a.issuer+`/.well-known/oauth-protected-resource/mcp"`)
			writeOAuthError(w, http.StatusUnauthorized, "invalid_token", "Missing or invalid access token")
			return
		}
		next.ServeHTTP(w, r)
	})
}
