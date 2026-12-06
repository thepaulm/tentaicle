package auth

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func TestOnlyAdminClientsCanInviteUsers(t *testing.T) {
	f := authFixture(t)
	adminEmail := "admin@example.test"
	admin := f.user(t, adminEmail, "admin")
	member := f.user(t, "member@example.test", "member")
	adminClient := approvedClient(t, f, admin, "desktop")
	memberClient := approvedClient(t, f, member, "laptop")
	agent, key := approvedAgent(t, f, admin, "office")
	adminAgent := agentAccess(t, f, agent.Agent, key)
	invite := func(token, body string, status int) {
		t.Helper()
		req, err := http.NewRequestWithContext(f.ctx, http.MethodPost, f.http.URL+"/v1/auth/users", bytes.NewBufferString(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		response, err := f.http.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer response.Body.Close()
		if response.StatusCode != status {
			t.Fatalf("user invitation got HTTP %d, want %d", response.StatusCode, status)
		}
		if status == http.StatusOK {
			var result map[string]string
			if err := json.NewDecoder(response.Body).Decode(&result); err != nil || result["email"] != "new@example.test" {
				t.Fatalf("unexpected invitation response: %v, %v", result, err)
			}
		}
	}
	const newUser = `{"email":" New@Example.Test "}`
	invite("", newUser, http.StatusUnauthorized)
	invite(adminClient.Access, newUser, http.StatusForbidden)
	if err := f.s.Store.GrantAdmin(f.ctx, adminEmail); err != nil {
		t.Fatal(err)
	}
	invite(memberClient.Access, newUser, http.StatusForbidden)
	invite(adminAgent.Access, newUser, http.StatusUnauthorized)
	invite(adminClient.Access, `{"email":"blocked@example.test","admin":true}`, http.StatusBadRequest)
	invite(adminClient.Access, `{"email":"invalid"}`, http.StatusBadRequest)
	invite(adminClient.Access, newUser, http.StatusOK)
	invite(adminClient.Access, newUser, http.StatusOK)

	users, err := f.s.Store.Users(f.ctx)
	if err != nil || len(users) != 3 {
		t.Fatalf("expected only the invited user to be added: %v, %v", users, err)
	}
	for _, user := range users {
		if !user.Enabled || user.Admin != (user.Email == adminEmail) {
			t.Fatalf("unexpected permissions for %s: enabled=%t admin=%t", user.Email, user.Enabled, user.Admin)
		}
	}
	if err := f.s.Store.RemoveUser(f.ctx, adminEmail); err != nil {
		t.Fatal(err)
	}
	invite(adminClient.Access, newUser, http.StatusUnauthorized)
	if err := f.s.Store.AddUser(f.ctx, adminEmail); err != nil {
		t.Fatal(err)
	}
	newAdminClient := approvedClient(t, f, admin, "desktop")
	invite(newAdminClient.Access, newUser, http.StatusForbidden)
}

func TestUpgradeAddsAdminRoleWithoutPromotingExistingUsers(t *testing.T) {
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
	if _, err := db.Exec(schema + `
		ALTER TABLE approvals ADD COLUMN approver_email TEXT NOT NULL DEFAULT '';
		UPDATE schema_version SET version=2;
		INSERT INTO users(id,email) VALUES('existing', 'existing@example.test');
	`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	users, err := store.Users(t.Context())
	if err != nil || len(users) != 1 || users[0].ID != "existing" || !users[0].Enabled || users[0].Admin {
		t.Fatalf("existing user changed on schema upgrade: %v, %v", users, err)
	}
}
