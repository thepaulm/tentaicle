package probe

import (
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/thepaulm/tentaicle/internal/auth"
)

func TestAgentEnrollmentUsesSavedLogin(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("Tentaicle agents run as regular users")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("TENTAICLE_REGISTRY_URL", "")
	t.Setenv("TENTAICLE_TOKEN_FILE", "")
	const email = "owner@example.test"
	enrollment := make(chan auth.ApprovalRequest, 1)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/auth/account", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer desktop-token" {
			http.Error(w, "expected the saved client credential", http.StatusUnauthorized)
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"email": email})
	})
	mux.HandleFunc("POST /v1/auth/approvals", func(w http.ResponseWriter, r *http.Request) {
		var request auth.ApprovalRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			http.Error(w, "invalid approval", http.StatusBadRequest)
			return
		}
		enrollment <- request
		json.NewEncoder(w).Encode(auth.PendingApproval{
			Code: "TESTCODE", PollToken: "poll", Expires: time.Now().Add(time.Minute).Unix(),
		})
	})
	mux.HandleFunc("POST /v1/auth/poll", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"status": "approved",
			"tokens": auth.Tokens{Agent: "agent-id", Name: "office", User: "user-id"},
		})
	})
	server := httptest.NewTLSServer(mux)
	defer server.Close()
	ca := filepath.Join(home, "registry.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	dir, err := auth.DefaultStateDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	desktop := auth.LocalState{
		Role: "client", Origin: server.URL, ID: "desktop-id",
		Tokens: auth.Tokens{Access: "desktop-token", Expires: time.Now().Add(time.Minute).Unix()},
	}
	data, err := json.Marshal(desktop)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "client.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"agent", "enroll", "--name", "office", "--registry-ca", ca}
	if err := tentaicleCommand(t.Context(), args, log.New(io.Discard, "", 0)); err != nil {
		t.Fatal(err)
	}
	got := <-enrollment
	if got.Kind != "agent" || got.Name != "office" || got.ApproverEmail != email {
		t.Fatalf("unexpected requested enrollment: %s %s %s", got.Kind, got.Name, got.ApproverEmail)
	}
	saved, err := auth.LoadState(filepath.Join(dir, "agents", "office"), "agent")
	if err != nil || saved.Origin != server.URL || saved.ApproverEmail != email || saved.ID != "agent-id" {
		t.Fatalf("saved agent does not match the approval: %v", err)
	}
}
