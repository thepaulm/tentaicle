package auth

import (
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

type testAuth struct {
	s        *Service
	http     *httptest.Server
	provider *httptest.Server
	key      *rsa.PrivateKey
	ctx      context.Context
	mu       sync.Mutex
	codes    map[string]struct{ JWT, Challenge string }
}

func authFixture(t *testing.T) *testAuth {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(filepath.Join(dir, "auth.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	_, signing, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f := &testAuth{ctx: ctx, key: rsaKey, codes: make(map[string]struct{ JWT, Challenge string })}
	f.s = newService(store, "", signing)
	f.http = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f.s.ServeHTTP(w, r) }))
	t.Cleanup(f.http.Close)
	f.s.Origin = f.http.URL
	f.provider = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/token" || r.Method != "POST" {
			http.NotFound(w, r)
			return
		}
		if r.ParseForm() != nil {
			http.Error(w, "invalid", 400)
			return
		}
		f.mu.Lock()
		value, ok := f.codes[r.Form.Get("code")]
		delete(f.codes, r.Form.Get("code"))
		f.mu.Unlock()
		if !ok || oauth2.S256ChallengeFromVerifier(r.Form.Get("code_verifier")) != value.Challenge {
			http.Error(w, "invalid code or PKCE verifier", 400)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"access_token": randomToken(), "token_type": "Bearer", "expires_in": 300, "id_token": value.JWT})
	}))
	t.Cleanup(f.provider.Close)
	f.s.oauthHTTP = f.provider.Client()
	f.s.oauth = oauth2.Config{ClientID: "test-client", ClientSecret: randomToken(), Endpoint: oauth2.Endpoint{AuthURL: f.provider.URL + "/authorize", TokenURL: f.provider.URL + "/token"}, RedirectURL: f.http.URL + "/v1/auth/google/callback", Scopes: []string{"openid", "email"}}
	f.s.verify = googleVerifier(oidc.NewVerifier("https://accounts.google.com", &oidc.StaticKeySet{PublicKeys: []crypto.PublicKey{&rsaKey.PublicKey}}, &oidc.Config{ClientID: "test-client", SupportedSigningAlgs: []string{oidc.RS256}}), f.provider.Client())
	return f
}
func (f *testAuth) user(t *testing.T, email, subject string) string {
	t.Helper()
	if err := f.s.Store.AddUser(f.ctx, email); err != nil {
		t.Fatal(err)
	}
	id, err := f.s.Store.acceptIdentity(f.ctx, GoogleIdentity{Issuer: "https://accounts.google.com", Subject: subject, Email: email, EmailVerified: true})
	if err != nil {
		t.Fatal(err)
	}
	return id
}
func (f *testAuth) jwt(t *testing.T, claims map[string]any) string {
	t.Helper()
	header := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256","kid":"test"}`))
	data, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	payload := header + "." + base64.RawURLEncoding.EncodeToString(data)
	sum := sha256.Sum256([]byte(payload))
	signature, err := rsa.SignPKCS1v15(rand.Reader, f.key, crypto.SHA256, sum[:])
	if err != nil {
		t.Fatal(err)
	}
	return payload + "." + base64.RawURLEncoding.EncodeToString(signature)
}
func (f *testAuth) postForm(t *testing.T, path string, form url.Values, origin string) *http.Response {
	t.Helper()
	req, err := http.NewRequestWithContext(f.ctx, "POST", f.http.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", origin)
	client := *f.http.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
func (f *testAuth) browserCallback(t *testing.T, p PendingApproval, email, subject string, mutate func(map[string]any)) *http.Response {
	t.Helper()
	start := f.postForm(t, "/v1/auth/google/start", url.Values{"code": {p.Code}}, f.http.URL)
	defer start.Body.Close()
	if start.StatusCode != http.StatusSeeOther {
		t.Fatalf("OAuth start status %d", start.StatusCode)
	}
	redirect, err := url.Parse(start.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	query := redirect.Query()
	claims := map[string]any{"iss": "https://accounts.google.com", "aud": "test-client", "sub": subject, "email": email, "email_verified": true, "nonce": query.Get("nonce"), "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
	if mutate != nil {
		mutate(claims)
	}
	code := randomToken()
	f.mu.Lock()
	f.codes[code] = struct{ JWT, Challenge string }{f.jwt(t, claims), query.Get("code_challenge")}
	f.mu.Unlock()
	callback := f.http.URL + "/v1/auth/google/callback?" + url.Values{"code": {code}, "state": {query.Get("state")}}.Encode()
	req, err := http.NewRequestWithContext(f.ctx, "GET", callback, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, cookie := range start.Cookies() {
		req.AddCookie(cookie)
	}
	res, err := f.http.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}
func pendingFor(t *testing.T, f *testAuth, kind, name, approverEmail string, pub []byte, replace bool) PendingApproval {
	t.Helper()
	p, err := f.s.CreateApproval(f.ctx, ApprovalRequest{Kind: kind, Name: name, ApproverEmail: approverEmail, PublicKey: pub, Replace: replace})
	if err != nil {
		t.Fatal(err)
	}
	return p
}
func ticketFrom(t *testing.T, res *http.Response) string {
	t.Helper()
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		t.Fatalf("callback status %d", res.StatusCode)
	}
	m := regexp.MustCompile(`name="ticket" value="([^"]+)"`).FindSubmatch(body)
	if len(m) != 2 {
		t.Fatal("missing approval ticket")
	}
	return string(m[1])
}
func (f *testAuth) assertNoIdentities(t *testing.T) {
	t.Helper()
	for _, table := range []string{"devices", "agents", "access_tokens"} {
		var count int
		if err := f.s.Store.db.QueryRowContext(f.ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("unexpected %s created before authorization", table)
		}
	}
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	if len(f.s.tickets) != 0 {
		t.Fatal("authorized browser ticket created for rejected user")
	}
}

func TestGoogleCallbackEnforcesOwnAllowListBeforeApproval(t *testing.T) {
	f := authFixture(t)
	p := pendingFor(t, f, "client", "desktop", "", nil, false)
	res := f.browserCallback(t, p, "stranger@example.test", "stranger", nil)
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatalf("valid unlisted identity got HTTP %d", res.StatusCode)
	}
	f.assertNoIdentities(t)
	if _, status, err := f.s.Poll(f.ctx, p.PollToken); err != nil || status != "pending" {
		t.Fatal("unapproved polling received credentials")
	}
}

func TestAccountEmailRequiresAnAuthenticatedClient(t *testing.T) {
	f := authFixture(t)
	owner := f.user(t, "owner@example.test", "owner")
	other := f.user(t, "other@example.test", "other")
	client := approvedClient(t, f, owner, "desktop")
	otherClient := approvedClient(t, f, other, "laptop")
	agent, key := approvedAgent(t, f, owner, "office")
	remote := agentAccess(t, f, agent.Agent, key)

	for _, check := range []struct {
		token, email string
	}{
		{"", ""},
		{remote.Access, ""},
		{client.Access, "owner@example.test"},
		{otherClient.Access, "other@example.test"},
	} {
		req, err := http.NewRequestWithContext(f.ctx, http.MethodGet, f.http.URL+"/v1/auth/account", nil)
		if err != nil {
			t.Fatal(err)
		}
		if check.token != "" {
			req.Header.Set("Authorization", "Bearer "+check.token)
		}
		result, err := f.http.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if check.email == "" {
			result.Body.Close()
			if result.StatusCode != http.StatusUnauthorized {
				t.Fatalf("non-client account lookup got HTTP %d", result.StatusCode)
			}
			continue
		}
		var reply map[string]string
		err = json.NewDecoder(result.Body).Decode(&reply)
		result.Body.Close()
		if result.StatusCode != http.StatusOK || err != nil || reply["email"] != check.email {
			t.Fatalf("account lookup got HTTP %d, email %q, error %v", result.StatusCode, reply["email"], err)
		}
	}
}

func TestGoogleEnrollmentReusesTheIntendedBrowserAccount(t *testing.T) {
	f := authFixture(t)
	const email = "owner@example.test"
	f.user(t, email, "owner")
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, check := range []struct {
		approval     PendingApproval
		prompt, hint string
	}{
		{pendingFor(t, f, "client", "desktop", "", nil, false), "select_account", ""},
		{pendingFor(t, f, "agent", "office", email, pub, false), "", email},
	} {
		response := f.postForm(t, "/v1/auth/google/start", url.Values{"code": {check.approval.Code}}, f.http.URL)
		response.Body.Close()
		redirect, err := url.Parse(response.Header.Get("Location"))
		if response.StatusCode != http.StatusSeeOther || err != nil {
			t.Fatalf("expected a Google redirect, got status %d, %v", response.StatusCode, err)
		}
		query := redirect.Query()
		if query.Get("prompt") != check.prompt || query.Get("login_hint") != check.hint {
			t.Fatal("Google redirect did not preserve the expected account selection behavior")
		}
	}
}

func TestAgentEnrollmentRequiresNamedGoogleApprover(t *testing.T) {
	f := authFixture(t)
	alice := f.user(t, "alice@example.test", "alice")
	bob := f.user(t, "bob@example.test", "bob")
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	for _, email := range []string{"", "invalid"} {
		if _, err := f.s.CreateApproval(f.ctx, ApprovalRequest{Kind: "agent", Name: "office", PublicKey: pub, ApproverEmail: email}); err == nil {
			t.Fatalf("accepted agent approver %q", email)
		}
	}
	p := pendingFor(t, f, "agent", "office", " Alice@Example.Test ", pub, false)
	for _, account := range []struct{ email, subject string }{
		{"bob@example.test", "bob"},   // Different allow-listed account.
		{"alice@example.test", "bob"}, // An existing subject now claiming the intended email.
	} {
		res := f.browserCallback(t, p, account.email, account.subject, nil)
		res.Body.Close()
		if res.StatusCode != http.StatusForbidden {
			t.Fatalf("wrong approver got HTTP %d", res.StatusCode)
		}
		f.assertNoIdentities(t)
	}
	if err := f.s.Approve(f.ctx, hash(p.PollToken), bob, ""); err == nil {
		t.Fatal("wrong account committed approval")
	}
	if _, status, err := f.s.Poll(f.ctx, p.PollToken); err != nil || status != "pending" {
		t.Fatal("wrong account consumed the code")
	}

	ticket := ticketFrom(t, f.browserCallback(t, p, "ALICE@example.test", "alice", nil))
	res := f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, f.http.URL)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("intended approver got HTTP %d", res.StatusCode)
	}
	tokens, status, err := f.s.Poll(f.ctx, p.PollToken)
	if err != nil || status != "approved" || tokens.User != alice || tokens.Agent == "" {
		t.Fatal("enrollment was not issued to the intended owner")
	}
}

func TestUpgradeInvalidatesUnboundAgentRequests(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "registry.sqlite")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ kind, status string }{
		{"agent", "pending"}, {"agent", "approved"}, {"agent", "complete"}, {"client", "pending"},
	} {
		id := row.kind + row.status
		if _, err := db.Exec(`INSERT INTO approvals(poll_hash,code,kind,status,name,public_key,replace_existing,expires)
			VALUES(?,?,?,?,?,X'',0,?)`, id, id, row.kind, row.status, "desktop", time.Now().Add(time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, id := range []string{"agentpending", "agentapproved", "agentcomplete", "clientpending"} {
		_, err := readApproval(context.Background(), s.db, "poll_hash", id)
		wantFound := id == "agentcomplete" || id == "clientpending"
		if (err == nil) != wantFound {
			t.Fatalf("unexpected migration result for %s: %v", id, err)
		}
	}
}

func TestGoogleCallbackRejectsInvalidIdentity(t *testing.T) {
	f := authFixture(t)
	if err := f.s.Store.AddUser(f.ctx, "alice@example.test"); err != nil {
		t.Fatal(err)
	}
	cases := map[string]func(map[string]any){
		"issuer":           func(c map[string]any) { c["iss"] = "https://attacker.example" },
		"audience":         func(c map[string]any) { c["aud"] = "other-client" },
		"nonce":            func(c map[string]any) { c["nonce"] = "different" },
		"expired":          func(c map[string]any) { c["exp"] = time.Now().Add(-time.Minute).Unix() },
		"unverified email": func(c map[string]any) { c["email_verified"] = false },
		"missing subject":  func(c map[string]any) { delete(c, "sub") },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			p := pendingFor(t, f, "client", "desktop", "", nil, false)
			res := f.browserCallback(t, p, "alice@example.test", "alice", mutate)
			res.Body.Close()
			if res.StatusCode != 403 {
				t.Fatalf("invalid identity got %d", res.StatusCode)
			}
			f.assertNoIdentities(t)
		})
	}
}
func TestBrowserApprovalIsExplicitOriginCheckedAndSingleUse(t *testing.T) {
	f := authFixture(t)
	f.user(t, "alice@example.test", "alice")
	page, err := f.http.Client().Get(f.http.URL + "/v1/auth/approve")
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if got := page.Header.Get("Referrer-Policy"); got != "strict-origin" {
		t.Fatalf("code entry page has referrer policy %q", got)
	}
	p := pendingFor(t, f, "client", "desktop", "", nil, false)
	callback := f.browserCallback(t, p, "alice@example.test", "alice", nil)
	ticket := ticketFrom(t, callback)
	if got := callback.Header.Get("Referrer-Policy"); got != "strict-origin" {
		t.Fatalf("confirmation page has referrer policy %q", got)
	}
	if _, status, err := f.s.Poll(f.ctx, p.PollToken); err != nil || status != "pending" {
		t.Fatal("OAuth login alone approved a device")
	}
	res := f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, "https://attacker.example")
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatal("cross-origin approval accepted")
	}
	res = f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, "null")
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatal("null origin approval accepted")
	}
	res = f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, f.http.URL)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("explicit approval failed")
	}
	res = f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, f.http.URL)
	res.Body.Close()
	if res.StatusCode != 403 {
		t.Fatal("approval ticket was replayed")
	}
	first, status, err := f.s.Poll(f.ctx, p.PollToken)
	if err != nil || status != "approved" || first.Device == "" {
		t.Fatal("no client credential after approval")
	}
	retry, status, err := f.s.Poll(f.ctx, p.PollToken)
	if err != nil || status != "approved" || retry.Device != first.Device || retry.Refresh != first.Refresh {
		t.Fatal("lost poll response cannot be retried safely")
	}
	if _, _, err := f.s.Poll(f.ctx, p.Code); err == nil {
		t.Fatal("public approval code retrieved credentials")
	}
}
func TestRemovalBetweenGoogleLoginApprovalAndIssuance(t *testing.T) {
	for _, at := range []string{"approval", "issuance"} {
		t.Run(at, func(t *testing.T) {
			f := authFixture(t)
			user := f.user(t, "alice@example.test", "alice")
			p := pendingFor(t, f, "client", "desktop", "", nil, false)
			ticket := ticketFrom(t, f.browserCallback(t, p, "alice@example.test", "alice", nil))
			if at == "issuance" {
				res := f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, f.http.URL)
				res.Body.Close()
				if res.StatusCode != 200 {
					t.Fatal("approval failed")
				}
			}
			if err := f.s.Store.RemoveUser(f.ctx, user); err != nil {
				t.Fatal(err)
			}
			if at == "approval" {
				res := f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, f.http.URL)
				res.Body.Close()
				if res.StatusCode != 403 {
					t.Fatal("removed user approved enrollment")
				}
			}
			if tokens, _, err := f.s.Poll(f.ctx, p.PollToken); err == nil && tokens.Access != "" {
				t.Fatal("removed user received credentials")
			}
			f.assertNoIdentities(t)
		})
	}
}
func TestIdentityBindingUsesSubjectAfterFirstLogin(t *testing.T) {
	f := authFixture(t)
	id := f.user(t, "alice@example.test", "alice")
	if _, err := f.s.Store.acceptIdentity(f.ctx, GoogleIdentity{Issuer: "https://accounts.google.com", Subject: "other", Email: "alice@example.test", EmailVerified: true}); err == nil {
		t.Fatal("reassigned email took over an existing user")
	}
	got, err := f.s.Store.acceptIdentity(f.ctx, GoogleIdentity{Issuer: "https://accounts.google.com", Subject: "alice", Email: "renamed@example.test", EmailVerified: true})
	if err != nil || got != id {
		t.Fatal("email change replaced the stable account identity")
	}
}
func TestCoordinatorPersistenceAndPrivateStorage(t *testing.T) {
	dir := t.TempDir()
	os.Chmod(dir, 0700)
	path := filepath.Join(dir, "auth.sqlite")
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddUser(context.Background(), "alice@example.test"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	users, err := s.Users(context.Background())
	if err != nil || len(users) != 1 {
		t.Fatal("coordinator restart lost identities")
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if leaked, err := OpenStore(path); err == nil {
		leaked.Close()
		t.Fatal("publicly readable database accepted")
	}
}
func testCA(t *testing.T, f *testAuth) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.http.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestGoogleIDTokenSignatureCannotBeReplacedWithClaims(t *testing.T) {
	f := authFixture(t)
	claims := map[string]any{"iss": "https://accounts.google.com", "aud": "test-client", "sub": "stranger", "email": "stranger@example.test", "email_verified": true, "nonce": randomToken(), "iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix()}
	token := f.jwt(t, claims)
	if _, err := f.s.verify(f.ctx, token); err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(token, ".")
	claims["email"] = "alice@example.test"
	claims["sub"] = "alice"
	data, err := json.Marshal(claims)
	if err != nil {
		t.Fatal(err)
	}
	parts[1] = base64.RawURLEncoding.EncodeToString(data)
	if _, err := f.s.verify(f.ctx, strings.Join(parts, ".")); err == nil {
		t.Fatal("forged identity claims accepted without a valid signature")
	}
}

func TestOAuthCallbackRequiresBrowserCookieAndState(t *testing.T) {
	f := authFixture(t)
	f.user(t, "alice@example.test", "alice")
	p := pendingFor(t, f, "client", "desktop", "", nil, false)
	res := f.postForm(t, "/v1/auth/google/start", url.Values{"code": {p.Code}}, f.http.URL)
	res.Body.Close()
	redirect, err := url.Parse(res.Header.Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	// Knowing the redirect's state is insufficient without the initiating browser cookie.
	callback := f.http.URL + "/v1/auth/google/callback?" + url.Values{"state": {redirect.Query().Get("state")}, "code": {randomToken()}}.Encode()
	reply, err := f.http.Client().Get(callback)
	if err != nil {
		t.Fatal(err)
	}
	reply.Body.Close()
	if reply.StatusCode != 403 {
		t.Fatal("callback accepted without its browser cookie")
	}
	f.assertNoIdentities(t)
}
