package auth

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
)

type approvalOutput struct {
	once  sync.Once
	ready chan string
}

func (o *approvalOutput) Write(data []byte) (int, error) {
	o.once.Do(func() { o.ready <- string(data) })
	return len(data), nil
}
func approveRunningClient(t *testing.T, f *testAuth, c *Client, name string) {
	t.Helper()
	out := &approvalOutput{ready: make(chan string, 1)}
	done := make(chan error, 1)
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	email := ""
	if c.Role == "agent" {
		email = "alice@example.test"
	}
	go func() { done <- c.Approval(ctx, name, email, false, out) }()
	var output string
	select {
	case output = <-out.ready:
	case <-f.ctx.Done():
		t.Fatal("client did not print approval instructions")
	}
	code := regexp.MustCompile(`Enter code: ([A-Z0-9_-]+)`).FindStringSubmatch(output)
	if len(code) != 2 {
		t.Fatal("missing approval code")
	}
	ticket := ticketFrom(t, f.browserCallback(t, PendingApproval{Code: code[1]}, "alice@example.test", "alice", nil))
	res := f.postForm(t, "/v1/auth/approve", url.Values{"ticket": {ticket}}, f.http.URL)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatal("approval failed")
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-f.ctx.Done():
		t.Fatal("client did not finish approval")
	}
}
func TestClientLoginEnrollmentRefreshAndLogoutOverHTTPS(t *testing.T) {
	f := authFixture(t)
	f.user(t, "alice@example.test", "alice")
	ca := testCA(t, f)
	client, err := NewClient(f.http.URL, filepath.Join(t.TempDir(), "identity"), "client", ca)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	agent, err := NewClient(f.http.URL, filepath.Join(t.TempDir(), "identity"), "agent", ca)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	approveRunningClient(t, f, client, "desktop")
	approveRunningClient(t, f, agent, "office")
	for _, c := range []*Client{client, agent} {
		access, err := c.Access(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		identity, err := f.s.Authenticate(f.ctx, access)
		if err != nil || identity.Role != c.Role {
			t.Fatal("approved identity has wrong role")
		}
		info, err := os.Stat(statePath(c.Dir, c.Role))
		if err != nil || info.Mode().Perm() != 0600 {
			t.Fatal("saved identity is not private")
		}
	}
	saved, err := LoadState(agent.Dir, "agent")
	if err != nil {
		t.Fatal(err)
	}
	private, err := DecodePrivateKey([]byte(saved.Seed))
	if err != nil {
		t.Fatal(err)
	}
	var public []byte
	if err := f.s.Store.db.QueryRowContext(f.ctx, "SELECT public_key FROM agents WHERE id=?", saved.ID).Scan(&public); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(public, private.Public().(ed25519.PublicKey)) {
		t.Fatal("coordinator did not enroll the locally generated key")
	}
	if err := client.withState(f.ctx, func(state *LocalState) error { state.Tokens.Expires = 0; return nil }); err != nil {
		t.Fatal(err)
	}
	var devices []Device
	if err := client.Authenticated(f.ctx, "GET", "/v1/auth/devices", nil, &devices); err != nil || len(devices) != 1 {
		t.Fatal("automatic refresh failed")
	}
	restarted, err := NewClient("", client.Dir, "client", ca)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	if restarted.Origin != client.Origin {
		t.Fatal("restart lost saved registry")
	}
	if err := restarted.Logout(f.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.Access(f.ctx); err == nil {
		t.Fatal("logout retained an approved identity")
	}
}

func TestAgentEnrollmentUsesSavedLoginAndRecoversLostResponse(t *testing.T) {
	f := authFixture(t)
	f.user(t, "alice@example.test", "alice")
	ca := testCA(t, f)
	login, err := NewClient(f.http.URL, filepath.Join(t.TempDir(), "client"), "client", ca)
	if err != nil {
		t.Fatal(err)
	}
	defer login.Close()
	approveRunningClient(t, f, login, "desktop")
	agent, err := NewClient(f.http.URL, filepath.Join(t.TempDir(), "agent"), "agent", ca)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()

	pub, key, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	request := agentEnrollment{Name: "office", PublicKey: pub}
	seed := base64.RawURLEncoding.EncodeToString(key.Seed())
	if err := agent.withState(f.ctx, func(state *LocalState) error {
		state.Name, state.Seed = request.Name, seed
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var registered enrolledAgent
	if err := login.Authenticated(f.ctx, http.MethodPost, enrollAgentPath, request, &registered); err != nil {
		t.Fatal(err)
	}
	if err := agent.EnrollWithLogin(f.ctx, login, "office"); err != nil {
		t.Fatal(err)
	}
	saved, err := LoadState(agent.Dir, "agent")
	if err != nil || saved.ID == "" || saved.ID != registered.Agent || saved.Seed != seed ||
		saved.ApproverEmail != "alice@example.test" || saved.Tokens.Refresh != "" {
		t.Fatal("retry did not recover the same agent identity with separate credentials")
	}
	access, err := agent.Access(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := agent.Request(f.ctx, http.MethodPost, enrollAgentPath, access, request, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("agent credential enrolled an agent: %v", err)
	}
	anotherKey, _, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	conflict := agentEnrollment{Name: request.Name, PublicKey: anotherKey}
	if err := login.Authenticated(f.ctx, http.MethodPost, enrollAgentPath, conflict, nil); err != httpStatusError(http.StatusConflict) {
		t.Fatalf("enrollment replaced an existing name: %v", err)
	}
	loginAccess, err := login.Access(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := login.Logout(f.ctx); err != nil {
		t.Fatal(err)
	}
	if err := login.Request(f.ctx, http.MethodPost, enrollAgentPath, loginAccess, conflict, nil); !errors.Is(err, ErrDenied) {
		t.Fatalf("revoked login enrolled an agent: %v", err)
	}
	if _, err := f.s.Authenticate(f.ctx, access); err != nil {
		t.Fatalf("client logout revoked the separate agent: %v", err)
	}
}

type loseRefreshResponse struct {
	base http.RoundTripper
	once bool
}

func (t *loseRefreshResponse) RoundTrip(r *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(r)
	if err == nil && strings.HasSuffix(r.URL.Path, "/refresh") && !t.once {
		t.once = true
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		return nil, errors.New("simulated lost refresh response")
	}
	return res, err
}
func TestClientRecoversLostRefreshResponseAfterRestart(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	tokens := approvedClient(t, f, user, "desktop")
	ca := testCA(t, f)
	client, err := NewClient(f.http.URL, filepath.Join(t.TempDir(), "identity"), "client", ca)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if err := client.withState(f.ctx, func(state *LocalState) error {
		state.ID = tokens.Device
		state.User = tokens.User
		state.Tokens = tokens
		state.Tokens.Expires = 0
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	client.HTTP.Transport = &loseRefreshResponse{base: client.HTTP.Transport}
	if _, err := client.Access(f.ctx); err == nil {
		t.Fatal("simulated connection loss was not observed")
	}
	saved, err := LoadState(client.Dir, "client")
	if err != nil || saved.Rotation == "" || saved.Tokens.Refresh != tokens.Refresh {
		t.Fatal("refresh retry state was not saved before rotation")
	}
	restarted, err := NewClient("", client.Dir, "client", ca)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	access, err := restarted.Access(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Authenticate(f.ctx, access); err != nil {
		t.Fatal("recovered credential was revoked")
	}
}
