package auth

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/thepaulm/tentaicle/internal/registry"
)

func TestApprovedRegistryOwnershipGrantsAndImmediateRevocation(t *testing.T) {
	f := authFixture(t)
	alice := f.user(t, "alice@example.test", "alice")
	bob := f.user(t, "bob@example.test", "bob")
	client := approvedClient(t, f, alice, "desktop")
	otherClient := approvedClient(t, f, bob, "other")
	agent, key := approvedAgent(t, f, alice, "office")
	approvedAgent(t, f, bob, "private")
	agentToken := agentAccess(t, f, agent.Agent, key)
	retired, retiredKey := approvedAgent(t, f, alice, "retired")
	retiredToken := agentAccess(t, f, retired.Agent, retiredKey)
	coordinator, err := registry.NewAuthenticated(f.ctx, nil, f.s)
	if err != nil {
		t.Fatal(err)
	}
	f.s.OnRevoke = coordinator.Revalidate
	server := httptest.NewTLSServer(coordinator)
	defer server.Close()
	dial := func(token string) *websocket.Conn {
		t.Helper()
		ws, _, err := registry.DialAccess(f.ctx, server.URL, token, server.Client())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ws.CloseNow() })
		return ws
	}
	write := func(ws *websocket.Conn, m registry.Message) {
		t.Helper()
		m.Version = registry.Version
		m.RequestID = "test"
		if err := wsjson.Write(f.ctx, ws, m); err != nil {
			t.Fatal(err)
		}
	}
	read := func(ws *websocket.Conn) registry.Message {
		t.Helper()
		var m registry.Message
		if err := wsjson.Read(f.ctx, ws, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	agentWS, clientWS := dial(agentToken.Access), dial(client.Access)
	write(agentWS, registry.Message{Type: "register", Mode: "terminal"})
	if read(agentWS).Type != "registered" {
		t.Fatal("agent could not register")
	}
	write(clientWS, registry.Message{Type: "list"})
	list := read(clientWS)
	if len(list.Machines) != 2 || list.Machines[0].Name != "office" || list.Machines[1].Name != "retired" {
		t.Fatalf("unexpected machine inventory: %+v", list.Machines)
	}
	if list.Machines[1].Online || list.Machines[1].ID != retired.Agent {
		t.Fatal("offline enrollment is missing its identity")
	}
	write(agentWS, registry.Message{Type: "list"})
	if read(agentWS).Code != "forbidden" {
		t.Fatal("agent listed user machines")
	}
	sdp := "v=0\r\na=fingerprint:sha-256 " + strings.Repeat("AA:", 31) + "AA\r\n"
	description, err := json.Marshal(map[string]string{"type": "offer", "sdp": sdp})
	if err != nil {
		t.Fatal(err)
	}
	write(clientWS, registry.Message{Type: "connect", Machine: "private", Mode: "terminal", Description: description})
	if read(clientWS).Code != "machine_unavailable" {
		t.Fatal("client reached another owner's remote")
	}
	write(clientWS, registry.Message{Type: "connect", Machine: "office", Mode: "terminal", Description: description})
	offer := read(agentWS)
	grant, err := VerifyGrant(offer.Grant, f.s.KeySet(), f.s.Origin)
	if err != nil || grant.Agent != agent.Agent || grant.Device != client.Device || grant.Fingerprint != strings.Repeat("aa", 32) {
		t.Fatal("coordinator did not bind the grant to the initiating identity and SDP fingerprint")
	}
	write(agentWS, registry.Message{Type: "answer", ConnectionID: offer.ConnectionID, Description: json.RawMessage(`{"type":"answer","sdp":"v=0"}`)})
	if read(clientWS).Grant != offer.Grant {
		t.Fatal("peers did not receive the same connection grant")
	}
	// Another account cannot revoke a known device ID belonging to Alice.
	api, err := NewClient(f.http.URL, filepath.Join(t.TempDir(), "identity"), "client", testCA(t, f))
	if err != nil {
		t.Fatal(err)
	}
	defer api.Close()
	revokeAgent := map[string]string{"kind": "agent", "id": list.Machines[1].ID}
	if err := api.Request(f.ctx, http.MethodPost, "/v1/auth/revoke", otherClient.Access, revokeAgent, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Authenticate(f.ctx, retiredToken.Access); err != nil {
		t.Fatal("another account revoked the agent")
	}
	if err := api.Request(f.ctx, http.MethodPost, "/v1/auth/revoke", client.Access, revokeAgent, nil); err != nil {
		t.Fatal(err)
	}
	if ws, _, err := registry.DialAccess(f.ctx, server.URL, retiredToken.Access, server.Client()); !errors.Is(err, registry.ErrUnauthorized) {
		if ws != nil {
			ws.CloseNow()
		}
		t.Fatal("removed agent could still reconnect")
	}
	write(clientWS, registry.Message{Type: "list"})
	if list := read(clientWS); len(list.Machines) != 1 || list.Machines[0].ID != agent.Agent || !list.Machines[0].Online {
		t.Fatalf("revoking the offline enrollment changed other machines: %+v", list.Machines)
	}
	if err := api.Request(f.ctx, http.MethodPost, "/v1/auth/revoke", otherClient.Access, map[string]string{"kind": "client", "id": client.Device}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Authenticate(f.ctx, client.Access); err != nil {
		t.Fatal("another account revoked the device")
	}
	if err := api.Request(f.ctx, http.MethodPost, "/v1/auth/revoke", client.Access, map[string]string{"kind": "client", "id": client.Device}, nil); err != nil {
		t.Fatal(err)
	}
	var closed registry.Message
	if err := wsjson.Read(f.ctx, clientWS, &closed); err == nil {
		t.Fatal("revoked active client remained connected")
	}
	if read(agentWS).Type != "closed" {
		t.Fatal("agent was not notified of revocation")
	}
	if ws, _, err := registry.DialAccess(f.ctx, server.URL, client.Access, server.Client()); !errors.Is(err, registry.ErrUnauthorized) {
		if ws != nil {
			ws.CloseNow()
		}
		t.Fatal("revoked access credential reconnected")
	}
	if ws, _, err := registry.DialAccess(f.ctx, server.URL, randomToken(), server.Client()); !errors.Is(err, registry.ErrUnauthorized) {
		if ws != nil {
			ws.CloseNow()
		}
		t.Fatal("unknown/test credential accepted by approved registry")
	}
}
