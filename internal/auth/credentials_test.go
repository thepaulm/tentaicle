package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/thepaulm/tentaicle/internal/registry"
)

func approvedClient(t *testing.T, f *testAuth, user, name string) Tokens {
	t.Helper()
	p := pendingFor(t, f, "client", name, "", nil, false)
	if err := f.s.Approve(f.ctx, hash(p.PollToken), user, ""); err != nil {
		t.Fatal(err)
	}
	tokens, _, err := f.s.Poll(f.ctx, p.PollToken)
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}
func approvedAgent(t *testing.T, f *testAuth, user, name string) (Tokens, ed25519.PrivateKey) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	var email string
	if err := f.s.Store.db.QueryRowContext(f.ctx, "SELECT email FROM users WHERE id=?", user).Scan(&email); err != nil {
		t.Fatal(err)
	}
	p := pendingFor(t, f, "agent", name, email, pub, false)
	if err := f.s.Approve(f.ctx, hash(p.PollToken), user, ""); err != nil {
		t.Fatal(err)
	}
	tokens, _, err := f.s.Poll(f.ctx, p.PollToken)
	if err != nil {
		t.Fatal(err)
	}
	return tokens, key
}
func agentAccess(t *testing.T, f *testAuth, id string, key ed25519.PrivateKey) Tokens {
	t.Helper()
	nonce, err := f.s.Challenge(f.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, AgentProof(f.s.Origin, id, nonce)))
	tokens, err := f.s.AgentToken(f.ctx, id, nonce, sig)
	if err != nil {
		t.Fatal(err)
	}
	return tokens
}
func TestRefreshRotationLostResponseAndReplay(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	initial := approvedClient(t, f, user, "desktop")
	rotation := randomToken()
	first, err := f.s.Refresh(f.ctx, initial.Device, initial.Refresh, rotation)
	if err != nil {
		t.Fatal(err)
	}
	if first.Refresh == initial.Refresh {
		t.Fatal("refresh credential did not rotate")
	}
	retry, err := f.s.Refresh(f.ctx, initial.Device, initial.Refresh, rotation)
	if err != nil || retry.Refresh != first.Refresh {
		t.Fatal("lost response could not recover the same replacement")
	}
	if _, err := f.s.Refresh(f.ctx, initial.Device, initial.Refresh, rotation); !errors.Is(err, ErrDenied) {
		t.Fatal("replayed previous refresh accepted more than once")
	}
	if _, err := f.s.Authenticate(f.ctx, first.Access); err == nil {
		t.Fatal("replay did not revoke credential family")
	}
}
func TestOldRefreshAfterReplacementUsedRevokesFamily(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	initial := approvedClient(t, f, user, "desktop")
	first, err := f.s.Refresh(f.ctx, initial.Device, initial.Refresh, randomToken())
	if err != nil {
		t.Fatal(err)
	}
	second, err := f.s.Refresh(f.ctx, first.Device, first.Refresh, randomToken())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Refresh(f.ctx, initial.Device, initial.Refresh, randomToken()); err == nil {
		t.Fatal("spent refresh reused")
	}
	if _, err := f.s.Authenticate(f.ctx, second.Access); err == nil {
		t.Fatal("spent refresh did not revoke the family")
	}
}
func TestForgedRefreshDoesNotRevokeAnotherDevice(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	initial := approvedClient(t, f, user, "desktop")
	if _, err := f.s.Refresh(f.ctx, initial.Device, randomToken(), randomToken()); err == nil {
		t.Fatal("forged refresh accepted")
	}
	if _, err := f.s.Authenticate(f.ctx, initial.Access); err != nil {
		t.Fatal("guessing a device ID revoked its credential")
	}
}
func TestAgentNonceRequiresPossessionAndIsSingleUse(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	agent, key := approvedAgent(t, f, user, "office")
	nonce, err := f.s.Challenge(f.ctx, agent.Agent)
	if err != nil {
		t.Fatal(err)
	}
	sig := base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, AgentProof(f.s.Origin, agent.Agent, nonce)))
	access, err := f.s.AgentToken(f.ctx, agent.Agent, nonce, sig)
	if err != nil {
		t.Fatal(err)
	}
	identity, err := f.s.Authenticate(f.ctx, access.Access)
	if err != nil || identity.Role != "agent" || identity.Machine != "office" {
		t.Fatal("agent credential has wrong scope")
	}
	if _, err := f.s.AgentToken(f.ctx, agent.Agent, nonce, sig); err == nil {
		t.Fatal("agent nonce replayed")
	}
	nonce, err = f.s.Challenge(f.ctx, agent.Agent)
	if err != nil {
		t.Fatal(err)
	}
	sig = base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, AgentProof("https://other.example", agent.Agent, nonce)))
	if _, err := f.s.AgentToken(f.ctx, agent.Agent, nonce, sig); err == nil {
		t.Fatal("cross-registry proof accepted")
	}
	sig = base64.RawURLEncoding.EncodeToString(ed25519.Sign(key, AgentProof(f.s.Origin, agent.Agent, nonce)))
	if _, err := f.s.AgentToken(f.ctx, agent.Agent, nonce, sig); err == nil {
		t.Fatal("bad proof did not consume its nonce")
	}
}
func TestReplacementNeedsExplicitApprovalAndRevokesOldAgent(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	old, key := approvedAgent(t, f, user, "office")
	oldAccess := agentAccess(t, f, old.Agent, key)
	pub, newKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	p := pendingFor(t, f, "agent", "office", "alice@example.test", pub, false)
	if err := f.s.Approve(f.ctx, hash(p.PollToken), user, old.Agent); err == nil {
		t.Fatal("name collision silently replaced a machine")
	}
	p = pendingFor(t, f, "agent", "office", "alice@example.test", pub, true)
	if err := f.s.Approve(f.ctx, hash(p.PollToken), user, old.Agent); err != nil {
		t.Fatal(err)
	}
	newAgent, _, err := f.s.Poll(f.ctx, p.PollToken)
	if err != nil {
		t.Fatal(err)
	}
	if newAgent.Agent == old.Agent {
		t.Fatal("replacement reused old identity")
	}
	if _, err := f.s.Authenticate(f.ctx, oldAccess.Access); err == nil {
		t.Fatal("replacement did not revoke old agent")
	}
	agentAccess(t, f, newAgent.Agent, newKey)
}
func TestGrantsAndLeasesAreBoundAndRevocable(t *testing.T) {
	f := authFixture(t)
	alice := f.user(t, "alice@example.test", "alice")
	bob := f.user(t, "bob@example.test", "bob")
	client := approvedClient(t, f, alice, "desktop")
	agent, key := approvedAgent(t, f, alice, "office")
	other, _ := approvedAgent(t, f, bob, "office")
	c, err := f.s.Authenticate(f.ctx, client.Access)
	if err != nil {
		t.Fatal(err)
	}
	aAccess := agentAccess(t, f, agent.Agent, key)
	a, err := f.s.Authenticate(f.ctx, aAccess.Access)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.NewConnection(f.ctx, c, registry.Credential{ID: other.Agent, User: bob, Role: "agent", Machine: "office"}, randomToken(), strings.Repeat("a", 64)); err == nil {
		t.Fatal("cross-owner connection granted")
	}
	id := randomToken()
	token, err := f.s.NewConnection(f.ctx, c, a, id, strings.Repeat("a", 64))
	if err != nil {
		t.Fatal(err)
	}
	grant, err := VerifyGrant(token, f.s.KeySet(), f.s.Origin)
	if err != nil || grant.Agent != agent.Agent || grant.Device != client.Device || grant.Connection != id {
		t.Fatal("grant binding failed")
	}
	if _, err := VerifyGrant(token+"x", f.s.KeySet(), f.s.Origin); err == nil {
		t.Fatal("forged grant accepted")
	}
	if _, err := VerifyGrant(token, f.s.KeySet(), "https://other.example"); err == nil {
		t.Fatal("cross-registry grant accepted")
	}
	lease, err := f.s.Renew(f.ctx, c, id)
	if err != nil {
		t.Fatal(err)
	}
	renewal, err := VerifyGrant(lease, f.s.KeySet(), f.s.Origin)
	if err != nil || renewal.Kind != "lease" || !SameConnection(grant, renewal) {
		t.Fatal("lease was not bound to its original connection")
	}
	if err := f.s.Store.RemoveUser(f.ctx, alice); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Renew(f.ctx, c, id); err == nil {
		t.Fatal("removed user renewed a lease")
	}
	if _, err := f.s.Authenticate(f.ctx, client.Access); err == nil {
		t.Fatal("removed user retained access")
	}
	if _, err := f.s.Authenticate(f.ctx, aAccess.Access); err == nil {
		t.Fatal("removed user's agent retained access")
	}
}
func TestApprovalAndGrantExpiry(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "alice@example.test", "alice")
	p := pendingFor(t, f, "client", "desktop", "", nil, false)
	if _, err := f.s.Store.db.ExecContext(f.ctx, "UPDATE approvals SET expires=?", time.Now().Add(-time.Minute).Unix()); err != nil {
		t.Fatal(err)
	}
	if err := f.s.Approve(f.ctx, hash(p.PollToken), user, ""); err == nil {
		t.Fatal("expired approval accepted")
	}
	if _, _, err := f.s.Poll(f.ctx, p.PollToken); err == nil {
		t.Fatal("expired approval polled")
	}
}
