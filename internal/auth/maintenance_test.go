package auth

import (
	"crypto/ed25519"
	"crypto/rand"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestBackupRestoresEnrollmentAndCredentials(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "backup@example.test", "backup-subject")
	client := approvedClient(t, f, user, "desktop")
	agent, key := approvedAgent(t, f, user, "office")
	agentToken := agentAccess(t, f, agent.Agent, key)
	dir := filepath.Join(t.TempDir(), "backup")
	now := time.Now()
	if err := f.s.Store.DailyBackup(f.ctx, dir, now); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "registry-"+now.UTC().Format("2006-01-02")+".sqlite")
	restored, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	service := newService(restored, f.s.Origin, f.s.signingKey)
	for _, token := range []string{client.Access, agentToken.Access} {
		credential, err := service.Authenticate(f.ctx, token)
		if err != nil || credential.User != user {
			t.Fatalf("restored credential rejected: %v", err)
		}
	}
	machines, err := service.Machines(f.ctx, user)
	if err != nil || len(machines) != 1 || machines[0].ID != agent.Agent {
		t.Fatalf("restored machine inventory: %+v (%v)", machines, err)
	}
}

func TestSigningKeyPromotionKeepsActiveLeases(t *testing.T) {
	f := authFixture(t)
	user := f.user(t, "rotate@example.test", "rotation-subject")
	client := approvedClient(t, f, user, "desktop")
	agent, key := approvedAgent(t, f, user, "office")
	agentToken := agentAccess(t, f, agent.Agent, key)
	c, err := f.s.Authenticate(f.ctx, client.Access)
	if err != nil {
		t.Fatal(err)
	}
	a, err := f.s.Authenticate(f.ctx, agentToken.Access)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	current, next := filepath.Join(dir, "current"), filepath.Join(dir, "next")
	_, newKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(current, EncodeSeed(f.s.signingKey), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(next, EncodeSeed(newKey), 0600); err != nil {
		t.Fatal(err)
	}
	keys, err := LoadSigningKeys(Config{SigningKeyFile: current, NextSigningKeyFile: next})
	if err != nil {
		t.Fatal(err)
	}
	f.s.SetSigningKeys(keys)
	advertised := f.s.KeySet()
	originalID, fingerprint := randomToken(), strings.Repeat("a", 64)
	if _, err := f.s.NewConnection(f.ctx, c, a, originalID, fingerprint); err != nil {
		t.Fatal(err)
	}
	promoted, err := LoadSigningKeys(Config{SigningKeyFile: next, NextSigningKeyFile: current})
	if err != nil {
		t.Fatal(err)
	}
	f.s.SetSigningKeys(promoted)
	lease, err := f.s.Renew(f.ctx, c, originalID)
	if err != nil {
		t.Fatal(err)
	}
	claim, err := VerifyGrant(lease, advertised, f.s.Origin)
	if err != nil || claim.Key != keys.current.id {
		t.Fatalf("existing lease failed after promotion: %v", err)
	}
	newGrant, err := f.s.NewConnection(f.ctx, c, a, randomToken(), fingerprint)
	if err != nil {
		t.Fatal(err)
	}
	claim, err = VerifyGrant(newGrant, advertised, f.s.Origin)
	if err != nil || claim.Key != keys.next.id {
		t.Fatalf("new grant failed after promotion: %v", err)
	}
}
