package auth

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/thepaulm/tentaicle/internal/registry"
	"golang.org/x/oauth2"
)

type Config struct {
	PublicURL             string               `json:"public_url"`
	GoogleCredentialsFile string               `json:"google_credentials_file"`
	NextSigningKeyFile    string               `json:"next_signing_key_file,omitempty"`
	SigningKeyFile        string               `json:"signing_key_file"`
	TURNMode              string               `json:"turn_mode,omitempty"`
	TURNSecretFile        string               `json:"turn_shared_secret_file,omitempty"`
	TURNTTL               int64                `json:"turn_credential_ttl_seconds,omitempty"`
	ICEServers            []registry.ICEServer `json:"ice_servers,omitempty"`
}

func Origin(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", errors.New("registry must be an HTTPS origin without credentials, query, or path")
	}
	host := strings.ToLower(u.Host)
	if u.Port() == "443" {
		host = strings.ToLower(u.Hostname())
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	return "https://" + host, nil
}

type verifiedToken struct {
	Identity GoogleIdentity
	Nonce    string
}
type verifyGoogle func(context.Context, string) (verifiedToken, error)
type browserFlow struct {
	Cookie, Nonce, Verifier, Approval string
	Expires                           time.Time
}
type browserTicket struct {
	Approval, User, OldAgent string
	Expires                  time.Time
}
type rateBucket struct {
	Count   int
	Expires time.Time
}

type Service struct {
	Store      *Store
	Origin     string
	signingKey ed25519.PrivateKey
	keyID      string
	keys       atomic.Pointer[signingKeys]
	oauth      oauth2.Config
	oauthHTTP  *http.Client
	verify     verifyGoogle
	mu         sync.Mutex
	flows      map[string]browserFlow
	tickets    map[string]browserTicket
	rates      map[string]rateBucket
	OnRevoke   func()
}

func NewService(ctx context.Context, cfg Config, store *Store) (*Service, error) {
	origin, err := Origin(cfg.PublicURL)
	if err != nil {
		return nil, err
	}
	data, err := registry.ReadPrivateFile(cfg.GoogleCredentialsFile)
	if err != nil {
		return nil, err
	}
	var google struct {
		Web struct {
			ClientID     string   `json:"client_id"`
			ClientSecret string   `json:"client_secret"`
			Redirects    []string `json:"redirect_uris"`
		} `json:"web"`
	}
	if json.Unmarshal(data, &google) != nil || google.Web.ClientID == "" || google.Web.ClientSecret == "" {
		return nil, errors.New("Google credentials must contain a Web application client")
	}
	callback := origin + "/v1/auth/google/callback"
	found := false
	for _, u := range google.Web.Redirects {
		if u == callback {
			found = true
		}
	}
	if !found {
		return nil, errors.New("Google client JSON must include the exact public /v1/auth/google/callback redirect URI")
	}
	keys, err := LoadSigningKeys(cfg)
	if err != nil {
		return nil, err
	}
	httpClient := &http.Client{Timeout: 10 * time.Second}
	provider, err := oidc.NewProvider(oidc.ClientContext(ctx, httpClient), "https://accounts.google.com")
	if err != nil {
		return nil, errors.New("cannot discover Google's identity provider over HTTPS")
	}
	verifier := provider.Verifier(&oidc.Config{ClientID: google.Web.ClientID, SupportedSigningAlgs: []string{oidc.RS256}})
	s := newService(store, origin, keys.current.private)
	s.SetSigningKeys(keys)
	s.oauth = oauth2.Config{ClientID: google.Web.ClientID, ClientSecret: google.Web.ClientSecret, Endpoint: provider.Endpoint(), RedirectURL: callback, Scopes: []string{oidc.ScopeOpenID, "email"}}
	s.oauthHTTP = httpClient
	s.verify = googleVerifier(verifier, httpClient)
	return s, nil
}

func googleVerifier(verifier *oidc.IDTokenVerifier, httpClient *http.Client) verifyGoogle {
	return func(ctx context.Context, raw string) (verifiedToken, error) {
		token, err := verifier.Verify(oidc.ClientContext(ctx, httpClient), raw)
		if err != nil {
			return verifiedToken{}, ErrDenied
		}
		var claims struct {
			Email    string `json:"email"`
			Verified bool   `json:"email_verified"`
		}
		if token.Claims(&claims) != nil {
			return verifiedToken{}, ErrDenied
		}
		issuer := token.Issuer
		if issuer == "accounts.google.com" {
			issuer = "https://accounts.google.com"
		}
		return verifiedToken{Identity: GoogleIdentity{Issuer: issuer, Subject: token.Subject, Email: claims.Email, EmailVerified: claims.Verified}, Nonce: token.Nonce}, nil
	}
}
func newService(store *Store, origin string, key ed25519.PrivateKey) *Service {
	id := sha256.Sum256(key.Public().(ed25519.PublicKey))
	return &Service{Store: store, Origin: origin, signingKey: key, keyID: hex.EncodeToString(id[:8]), flows: map[string]browserFlow{}, tickets: map[string]browserTicket{}, rates: map[string]rateBucket{}}
}
func (s *Service) revokeChanged() {
	if s.OnRevoke != nil {
		s.OnRevoke()
	}
}

func (s *Service) allowRate(r *http.Request, scope string, limit int) bool {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	if parsed := net.ParseIP(ip); parsed != nil && parsed.IsLoopback() {
		if forwarded := net.ParseIP(r.Header.Get("X-Forwarded-For")); forwarded != nil {
			ip = forwarded.String()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for key, b := range s.rates {
		if now.After(b.Expires) {
			delete(s.rates, key)
		}
	}
	key := scope + ":" + ip
	b, ok := s.rates[key]
	if !ok {
		if len(s.rates) >= 1024 {
			return false
		}
		b.Expires = now.Add(time.Minute)
	}
	b.Count++
	s.rates[key] = b
	return b.Count <= limit
}
func (s *Service) browserOrigin(r *http.Request) bool { return r.Header.Get("Origin") == s.Origin }
func (s *Service) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; form-action 'self' https://accounts.google.com; frame-ancestors 'none'; base-uri 'none'")
	u, _ := url.Parse(s.Origin)
	if !strings.EqualFold(r.Host, u.Host) || (r.Header.Get("Origin") != "" && !s.browserOrigin(r)) {
		http.Error(w, "invalid origin", http.StatusForbidden)
		return
	}
	if !s.allowRate(r, "all", 600) {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	switch r.Method + " " + r.URL.Path {
	case "GET /v1/auth/approve":
		s.render(w, http.StatusOK, pageData{Title: "Approve Tentaicle", EnterCode: true})
	case "POST /v1/auth/google/start":
		s.startGoogle(w, r)
	case "GET /v1/auth/google/callback":
		s.googleCallback(w, r)
	case "POST /v1/auth/approve":
		s.approveBrowser(w, r)
	case "POST /v1/auth/approvals":
		if !s.allowRate(r, "create", 10) {
			deny(w, http.StatusTooManyRequests)
			return
		}
		var req ApprovalRequest
		if !readJSON(w, r, &req) {
			return
		}
		pending, err := s.CreateApproval(r.Context(), req)
		if err != nil {
			deny(w, http.StatusBadRequest)
			return
		}
		respond(w, pending)
	case "POST " + enrollAgentPath:
		if !s.allowRate(r, "enroll-agent", 10) {
			deny(w, http.StatusTooManyRequests)
			return
		}
		s.enrollAgent(w, r)
	case "POST /v1/auth/poll":
		if !s.allowRate(r, "poll", 120) {
			deny(w, http.StatusTooManyRequests)
			return
		}
		var req struct {
			Token string `json:"poll_token"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		tokens, status, err := s.Poll(r.Context(), req.Token)
		if err != nil {
			deny(w, http.StatusForbidden)
			return
		}
		var result any
		if status == "approved" {
			result = tokens
		}
		respond(w, map[string]any{"status": status, "tokens": result})
	case "POST /v1/auth/refresh":
		var req struct {
			Device   string `json:"device_id"`
			Secret   string `json:"refresh_token"`
			Rotation string `json:"rotation_id"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		tokens, err := s.Refresh(r.Context(), req.Device, req.Secret, req.Rotation)
		if err != nil {
			deny(w, http.StatusUnauthorized)
			return
		}
		respond(w, tokens)
	case "POST /v1/auth/challenge":
		if !s.allowRate(r, "challenge", 60) {
			deny(w, http.StatusTooManyRequests)
			return
		}
		var req struct {
			Agent string `json:"agent_id"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		if len(req.Agent) != 43 {
			deny(w, http.StatusBadRequest)
			return
		}
		nonce, err := s.Challenge(r.Context(), req.Agent)
		if err != nil {
			deny(w, http.StatusForbidden)
			return
		}
		respond(w, map[string]string{"nonce": nonce})
	case "POST /v1/auth/agent-token":
		var req struct {
			Agent     string `json:"agent_id"`
			Nonce     string `json:"nonce"`
			Signature string `json:"signature"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		tokens, err := s.AgentToken(r.Context(), req.Agent, req.Nonce, req.Signature)
		if err != nil {
			deny(w, http.StatusUnauthorized)
			return
		}
		respond(w, tokens)
	case "GET /v1/auth/keys":
		respond(w, s.KeySet())
	case "POST /v1/auth/lease":
		identity, ok := s.clientIdentity(w, r)
		if !ok {
			return
		}
		var req struct {
			Connection string `json:"connection_id"`
		}
		if !readJSON(w, r, &req) {
			return
		}
		lease, err := s.Renew(r.Context(), identity, req.Connection)
		if err != nil {
			deny(w, http.StatusForbidden)
			return
		}
		respond(w, map[string]string{"lease": lease})
	case "GET /v1/auth/account":
		identity, ok := s.clientIdentity(w, r)
		if !ok {
			return
		}
		var email string
		err := s.Store.db.QueryRowContext(r.Context(),
			"SELECT email FROM users WHERE id=? AND enabled=1 AND issuer IS NOT NULL AND subject IS NOT NULL",
			identity.User).Scan(&email)
		if errors.Is(err, sql.ErrNoRows) {
			deny(w, http.StatusForbidden)
			return
		}
		if err != nil {
			deny(w, http.StatusInternalServerError)
			return
		}
		respond(w, map[string]string{"email": email})
	case "GET /v1/auth/devices":
		s.listDevices(w, r)
	case "POST /v1/auth/users":
		s.inviteUser(w, r)
	case "POST /v1/auth/revoke":
		s.revokeIdentity(w, r)
	default:
		http.NotFound(w, r)
	}
}
func readJSON(w http.ResponseWriter, r *http.Request, out any) bool {
	if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		deny(w, http.StatusUnsupportedMediaType)
		return false
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16*1024)
	d := json.NewDecoder(r.Body)
	d.DisallowUnknownFields()
	if d.Decode(out) != nil {
		deny(w, http.StatusBadRequest)
		return false
	}
	var extra any
	if d.Decode(&extra) != io.EOF {
		deny(w, http.StatusBadRequest)
		return false
	}
	return true
}
func respond(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *Service) inviteUser(w http.ResponseWriter, r *http.Request) {
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok {
		deny(w, http.StatusUnauthorized)
		return
	}
	var request struct {
		Email string `json:"email"`
	}
	if !readJSON(w, r, &request) {
		return
	}
	email, err := s.Store.inviteUser(r.Context(), token, request.Email)
	switch {
	case err == nil:
		respond(w, map[string]string{"email": email})
	case errors.Is(err, ErrDenied):
		deny(w, http.StatusUnauthorized)
	case errors.Is(err, errAdminNeeded):
		deny(w, http.StatusForbidden)
	case errors.Is(err, errInvalidEmail):
		deny(w, http.StatusBadRequest)
	default:
		deny(w, http.StatusInternalServerError)
	}
}
func deny(w http.ResponseWriter, status int) { http.Error(w, http.StatusText(status), status) }
func (s *Service) clientIdentity(w http.ResponseWriter, r *http.Request) (registry.Credential, bool) {
	header := r.Header.Get("Authorization")
	if !strings.HasPrefix(header, "Bearer ") {
		deny(w, http.StatusUnauthorized)
		return registry.Credential{}, false
	}
	identity, err := s.Authenticate(r.Context(), strings.TrimPrefix(header, "Bearer "))
	if err != nil || identity.Role != "client" {
		deny(w, http.StatusUnauthorized)
		return registry.Credential{}, false
	}
	return identity, true
}

func (s *Service) startGoogle(w http.ResponseWriter, r *http.Request) {
	if !s.browserOrigin(r) || !s.allowRate(r, "browser", 20) {
		deny(w, http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil {
		deny(w, http.StatusBadRequest)
		return
	}
	code := strings.ToUpper(strings.TrimSpace(r.PostForm.Get("code")))
	a, err := readApproval(r.Context(), s.Store.db, "code", code)
	if err != nil || a.Status != "pending" {
		deny(w, http.StatusForbidden)
		return
	}
	state, cookie, nonce, verifier := randomToken(), randomToken(), randomToken(), oauth2.GenerateVerifier()
	s.mu.Lock()
	s.cleanBrowserLocked()
	if len(s.flows) >= 512 {
		s.mu.Unlock()
		deny(w, http.StatusTooManyRequests)
		return
	}
	s.flows[hash(state)] = browserFlow{Cookie: hash(cookie), Nonce: nonce, Verifier: verifier, Approval: a.Hash, Expires: time.Now().Add(10 * time.Minute)}
	s.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: "__Secure-tentaicle-oauth", Value: cookie, Path: "/v1/auth/google/", Secure: true, HttpOnly: true, SameSite: http.SameSiteLaxMode, MaxAge: 600})
	options := []oauth2.AuthCodeOption{oauth2.SetAuthURLParam("nonce", nonce), oauth2.S256ChallengeOption(verifier)}
	if a.Kind == "agent" {
		options = append(options, oauth2.SetAuthURLParam("login_hint", a.ApproverEmail))
	} else {
		options = append(options, oauth2.SetAuthURLParam("prompt", "select_account"))
	}
	http.Redirect(w, r, s.oauth.AuthCodeURL(state, options...), http.StatusSeeOther)
}
func (s *Service) googleCallback(w http.ResponseWriter, r *http.Request) {
	event, user := "google_login_denied", ""
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), time.Second)
		defer cancel()
		_ = storeAccessEvent(ctx, s.Store.db, event, user, "", "")
		slog.Info("Google login", "result", event)
	}()
	state := r.URL.Query().Get("state")
	if len(state) > 128 {
		deny(w, http.StatusForbidden)
		return
	}
	s.mu.Lock()
	flow, ok := s.flows[hash(state)]
	delete(s.flows, hash(state))
	s.mu.Unlock()
	cookie, err := r.Cookie("__Secure-tentaicle-oauth")
	http.SetCookie(w, &http.Cookie{Name: "__Secure-tentaicle-oauth", Path: "/v1/auth/google/", Secure: true, HttpOnly: true, MaxAge: -1, SameSite: http.SameSiteLaxMode})
	if !ok || time.Now().After(flow.Expires) || err != nil || subtle.ConstantTimeCompare([]byte(hash(cookie.Value)), []byte(flow.Cookie)) != 1 || r.URL.Query().Get("error") != "" {
		deny(w, http.StatusForbidden)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	if s.oauthHTTP != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, s.oauthHTTP)
	}
	token, err := s.oauth.Exchange(ctx, r.URL.Query().Get("code"), oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		deny(w, http.StatusForbidden)
		return
	}
	raw, ok := token.Extra("id_token").(string)
	if !ok {
		deny(w, http.StatusForbidden)
		return
	}
	identity, err := s.verify(ctx, raw)
	if err != nil || identity.Nonce != flow.Nonce {
		deny(w, http.StatusForbidden)
		return
	}
	a, err := readApproval(ctx, s.Store.db, "poll_hash", flow.Approval)
	if err != nil || a.Status != "pending" {
		deny(w, http.StatusForbidden)
		return
	}
	if a.Kind == "agent" && (a.ApproverEmail == "" || !strings.EqualFold(identity.Identity.Email, a.ApproverEmail)) {
		s.render(w, http.StatusForbidden, pageData{Title: "Account cannot approve this enrollment", Message: "Open the approval page again and sign in with the Google account specified on the remote."})
		return
	}
	// Check allow-list membership and stable Google subject before issuing a ticket.
	user, err = s.Store.acceptIdentity(ctx, identity.Identity)
	if err != nil {
		deny(w, http.StatusForbidden)
		return
	}
	oldAgent := ""
	if a.Kind == "agent" {
		if a.User != user {
			deny(w, http.StatusForbidden)
			return
		}
		err := s.Store.db.QueryRowContext(ctx, "SELECT id FROM agents WHERE user_id=? AND name=? AND revoked=0", user, a.Name).Scan(&oldAgent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			deny(w, http.StatusInternalServerError)
			return
		}
		if oldAgent != "" && !a.Replace {
			s.render(w, http.StatusConflict, pageData{Title: "Name already enrolled", Message: "Choose another name or explicitly request replacement with --replace."})
			return
		}
	}
	ticket := randomToken()
	s.mu.Lock()
	s.cleanBrowserLocked()
	if len(s.tickets) >= 512 {
		s.mu.Unlock()
		deny(w, http.StatusTooManyRequests)
		return
	}
	s.tickets[hash(ticket)] = browserTicket{Approval: a.Hash, User: user, OldAgent: oldAgent, Expires: time.Now().Add(5 * time.Minute)}
	s.mu.Unlock()
	keyFingerprint := ""
	if a.Kind == "agent" {
		sum := sha256.Sum256(a.PublicKey)
		keyFingerprint = hex.EncodeToString(sum[:])
	}
	event = "google_login_verified"
	s.render(w, http.StatusOK, pageData{Title: "Approve Tentaicle", Email: identity.Identity.Email, Name: a.Name, Kind: a.Kind, Code: a.Code, Ticket: ticket, Replacing: oldAgent != "", Fingerprint: keyFingerprint})
}
func (s *Service) approveBrowser(w http.ResponseWriter, r *http.Request) {
	if !s.browserOrigin(r) {
		deny(w, http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if r.ParseForm() != nil {
		deny(w, http.StatusBadRequest)
		return
	}
	token := r.PostForm.Get("ticket")
	s.mu.Lock()
	ticket, ok := s.tickets[hash(token)]
	delete(s.tickets, hash(token))
	s.mu.Unlock()
	if !ok || time.Now().After(ticket.Expires) {
		deny(w, http.StatusForbidden)
		return
	}
	if s.Approve(r.Context(), ticket.Approval, ticket.User, ticket.OldAgent) != nil {
		deny(w, http.StatusForbidden)
		return
	}
	s.render(w, http.StatusOK, pageData{Title: "Approved", Message: "Return to Tentaicle to finish. You can close this page."})
}
func (s *Service) cleanBrowserLocked() {
	now := time.Now()
	for k, v := range s.flows {
		if now.After(v.Expires) {
			delete(s.flows, k)
		}
	}
	for k, v := range s.tickets {
		if now.After(v.Expires) {
			delete(s.tickets, k)
		}
	}
}

type pageData struct {
	Title, Message, Email, Name, Kind, Code, Ticket, Fingerprint string
	EnterCode, Replacing                                         bool
}

var approvalPage = template.Must(template.New("approval").Parse(`<!doctype html><html lang="en"><meta charset="utf-8"><meta name="viewport" content="width=device-width"><title>{{.Title}}</title><body><main><h1>{{.Title}}</h1>{{if .Message}}<p>{{.Message}}</p>{{end}}{{if .EnterCode}}<form method="post" action="/v1/auth/google/start"><label>Code shown by Tentaicle <input name="code" required maxlength="16" autocomplete="off"></label><button type="submit">Sign in with Google</button></form>{{end}}{{if .Ticket}}<p>Signed in as {{.Email}}</p><p>Approve {{.Kind}} <strong>{{.Name}}</strong> with code <strong>{{.Code}}</strong>?</p>{{if .Fingerprint}}<p>Machine key fingerprint: <code>{{.Fingerprint}}</code></p>{{end}}{{if .Replacing}}<p><strong>This replaces the existing machine and revokes its access.</strong></p>{{end}}<p>Approve only if you started this request and the name and code match your terminal.</p><form method="post" action="/v1/auth/approve"><input type="hidden" name="ticket" value="{{.Ticket}}"><button type="submit">Approve</button></form>{{end}}</main></body></html>`))

func (s *Service) render(w http.ResponseWriter, status int, data pageData) {
	if data.EnterCode || data.Ticket != "" {
		// Browsers send Origin: null on form POSTs under no-referrer.
		// strict-origin preserves the origin check and omits callback query data.
		w.Header().Set("Referrer-Policy", "strict-origin")
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	approvalPage.Execute(w, data)
}

type Device struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Revoked bool   `json:"revoked"`
	Expires int64  `json:"expires_at"`
}

func (s *Service) listDevices(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.clientIdentity(w, r)
	if !ok {
		return
	}
	rows, err := s.Store.db.QueryContext(r.Context(), "SELECT id,name,revoked,expires FROM devices WHERE user_id=? ORDER BY expires DESC LIMIT 256", identity.User)
	if err != nil {
		deny(w, 500)
		return
	}
	defer rows.Close()
	devices := []Device{}
	for rows.Next() {
		var d Device
		if rows.Scan(&d.ID, &d.Name, &d.Revoked, &d.Expires) != nil {
			deny(w, 500)
			return
		}
		devices = append(devices, d)
	}
	if rows.Err() != nil {
		deny(w, 500)
		return
	}
	respond(w, devices)
}
func (s *Service) revokeIdentity(w http.ResponseWriter, r *http.Request) {
	identity, ok := s.clientIdentity(w, r)
	if !ok {
		return
	}
	var req struct {
		Kind string `json:"kind"`
		ID   string `json:"id,omitempty"`
		Name string `json:"name,omitempty"`
	}
	if !readJSON(w, r, &req) {
		return
	}
	var err error
	if req.Kind == "client" {
		_, err = s.Store.db.ExecContext(r.Context(), "UPDATE devices SET revoked=1 WHERE id=? AND user_id=?", req.ID, identity.User)
	} else if req.Kind == "agent" {
		_, err = s.Store.db.ExecContext(r.Context(), "UPDATE agents SET revoked=1 WHERE user_id=? AND (id=? OR name=?)", identity.User, req.ID, req.Name)
	} else {
		deny(w, 400)
		return
	}
	if err != nil {
		deny(w, 500)
		return
	}
	s.revokeChanged()
	respond(w, map[string]bool{"revoked": true})
}

// Keep raw private key encoding in a dedicated file, not in public configuration.
func EncodeSeed(key ed25519.PrivateKey) []byte {
	return []byte(base64.RawURLEncoding.EncodeToString(key.Seed()) + "\n")
}
