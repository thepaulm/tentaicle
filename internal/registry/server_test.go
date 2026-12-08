package registry

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

type testRegistry struct {
	server *Server
	http   *httptest.Server
	tokens map[string]string
	ctx    context.Context
}

func testServer(t *testing.T) *testRegistry {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	fixture := &testRegistry{ctx: ctx, tokens: make(map[string]string)}
	config := Config{}
	for name, identity := range map[string]Credential{
		"alice-client": {User: "alice", Role: "client"},
		"alice-a":      {User: "alice", Role: "agent", Machine: "a"},
		"alice-b":      {User: "alice", Role: "agent", Machine: "b"},
		"bob-client":   {User: "bob", Role: "client"},
		"bob-private":  {User: "bob", Role: "agent", Machine: "private"},
	} {
		random := make([]byte, 32)
		if _, err := rand.Read(random); err != nil {
			t.Fatal(err)
		}
		token := base64.RawURLEncoding.EncodeToString(random)
		hash := sha256.Sum256([]byte(token))
		identity.TokenHash = hex.EncodeToString(hash[:])
		fixture.tokens[name] = token
		config.Credentials = append(config.Credentials, identity)
	}
	var err error
	fixture.server, err = New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	fixture.http = httptest.NewTLSServer(fixture.server)
	t.Cleanup(fixture.http.Close)
	return fixture
}

func (f *testRegistry) dial(t *testing.T, identity string) *websocket.Conn {
	t.Helper()
	ws, _, err := websocket.Dial(f.ctx, "wss"+strings.TrimPrefix(f.http.URL, "https")+"/v1/probe/signal", &websocket.DialOptions{
		HTTPClient: f.http.Client(), HTTPHeader: http.Header{"Authorization": []string{"Bearer " + f.tokens[identity]}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ws.CloseNow() })
	if ready := f.read(t, ws); ready.Type != "ready" {
		t.Fatalf("expected ready, got %s", ready.Type)
	}
	return ws
}

func (f *testRegistry) write(t *testing.T, ws *websocket.Conn, m Message) {
	t.Helper()
	m.Version = Version
	if m.RequestID == "" {
		m.RequestID = "test"
	}
	if err := wsjson.Write(f.ctx, ws, m); err != nil {
		t.Fatal(err)
	}
}

func (f *testRegistry) read(t *testing.T, ws *websocket.Conn) Message {
	t.Helper()
	var m Message
	if err := wsjson.Read(f.ctx, ws, &m); err != nil {
		t.Fatal(err)
	}
	if m.Version != Version {
		t.Fatalf("wrong version: %d", m.Version)
	}
	return m
}

func TestICEUpdatePreservesActiveConnection(t *testing.T) {
	f := testServer(t)
	agent := f.dial(t, "alice-a")
	client := f.dial(t, "alice-client")
	f.write(t, client, Message{Type: "connect", Machine: "a", Description: json.RawMessage(`{"type":"offer","sdp":"v=0"}`)})
	offer := f.read(t, agent)
	f.write(t, agent, Message{Type: "answer", ConnectionID: offer.ConnectionID, Description: json.RawMessage(`{"type":"answer","sdp":"v=0"}`)})
	if answer := f.read(t, client); answer.Type != "answer" {
		t.Fatal("failed to establish connection before ICE update")
	}

	const url = "turns:turn.example.com:443?transport=tcp"
	if err := f.server.SetICEServers([]ICEServer{
		{URLs: []string{url}, Username: "test-user", Credential: "test-password"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.server.SetICEServers([]ICEServer{{URLs: []string{url}}}); err == nil {
		t.Fatal("accepted TURN configuration without credentials")
	}

	ws, _, err := websocket.Dial(f.ctx, "wss"+strings.TrimPrefix(f.http.URL, "https")+"/v1/probe/signal", &websocket.DialOptions{
		HTTPClient: f.http.Client(), HTTPHeader: http.Header{"Authorization": []string{"Bearer " + f.tokens["alice-client"]}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	ready := f.read(t, ws)
	if len(ready.ICEServers) != 1 || len(ready.ICEServers[0].URLs) != 1 || ready.ICEServers[0].URLs[0] != url {
		t.Fatal("new peer did not receive the updated ICE configuration")
	}
	f.write(t, client, Message{Type: "list"})
	for _, machine := range f.read(t, client).Machines {
		if machine.Name == "a" && machine.Online && machine.Busy {
			return
		}
	}
	t.Fatal("active connection was lost during the ICE configuration update")
}

func TestAuthenticationAndTLS(t *testing.T) {
	f := testServer(t)
	_, response, err := websocket.Dial(f.ctx, "wss"+strings.TrimPrefix(f.http.URL, "https")+"/v1/probe/signal", &websocket.DialOptions{
		HTTPClient: f.http.Client(), HTTPHeader: http.Header{"Authorization": []string{"Bearer invalid"}},
	})
	if err == nil || response == nil || response.StatusCode != http.StatusUnauthorized {
		t.Fatal("invalid credential was not rejected")
	}
	dir := t.TempDir()
	tokenFile, caFile := filepath.Join(dir, "client.token"), filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(tokenFile, []byte(f.tokens["alice-client"]), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(caFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: f.http.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Dial(f.ctx, "http://127.0.0.1:8080", tokenFile, caFile); err == nil {
		t.Fatal("accepted cleartext HTTP")
	}
	if _, _, err := Dial(f.ctx, f.http.URL, tokenFile, ""); err == nil {
		t.Fatal("accepted untrusted TLS certificate")
	}
	ws, ready, err := Dial(f.ctx, f.http.URL, tokenFile, caFile)
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if ready.Type != "ready" {
		t.Fatal("no ready message")
	}
	if err := os.Chmod(tokenFile, 0644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Dial(f.ctx, f.http.URL, tokenFile, caFile); err == nil {
		t.Fatal("accepted publicly readable credential file")
	}
}

func TestOwnershipAndRoleRestrictions(t *testing.T) {
	f := testServer(t)
	agent := f.dial(t, "alice-a")
	f.dial(t, "bob-private")
	client := f.dial(t, "alice-client")
	f.write(t, client, Message{Type: "list"})
	list := f.read(t, client)
	if list.Type != "machines" || len(list.Machines) != 2 || list.Machines[0].Name != "a" || !list.Machines[0].Online || list.Machines[1].Name != "b" || list.Machines[1].Online {
		t.Fatalf("wrong or leaked inventory: %+v", list.Machines)
	}
	f.write(t, agent, Message{Type: "list"})
	if got := f.read(t, agent); got.Code != "forbidden" {
		t.Fatal("agent listed other machines")
	}
	f.write(t, agent, Message{Type: "connect", Machine: "private", Description: json.RawMessage(`{"type":"offer","sdp":"v=0"}`)})
	if got := f.read(t, agent); got.Code != "forbidden" {
		t.Fatal("agent initiated connection")
	}
	f.write(t, client, Message{Type: "connect", Machine: "private", Description: json.RawMessage(`{"type":"offer","sdp":"v=0"}`)})
	if got := f.read(t, client); got.Code != "machine_unavailable" {
		t.Fatal("client reached another owner's agent")
	}
}

func TestRoutingReplayAndDisconnect(t *testing.T) {
	f := testServer(t)
	agent, otherAgent := f.dial(t, "alice-a"), f.dial(t, "alice-b")
	client, otherClient := f.dial(t, "alice-client"), f.dial(t, "alice-client")
	f.write(t, client, Message{Type: "connect", Machine: "a", Description: json.RawMessage(`{"type":"offer","sdp":"v=0"}`)})
	offer := f.read(t, agent)
	if offer.Type != "offer" || len(offer.ConnectionID) != 32 {
		t.Fatal("offer not routed")
	}
	answer := Message{Type: "answer", ConnectionID: offer.ConnectionID, Description: json.RawMessage(`{"type":"answer","sdp":"v=0"}`)}
	f.write(t, otherAgent, answer)
	if got := f.read(t, otherAgent); got.Code != "invalid_connection" {
		t.Fatal("wrong agent supplied answer")
	}
	f.write(t, agent, answer)
	if got := f.read(t, client); got.Type != "answer" || got.ConnectionID != offer.ConnectionID {
		t.Fatal("answer not routed to initiating client")
	}
	f.write(t, agent, answer)
	if got := f.read(t, agent); got.Code != "invalid_connection" {
		t.Fatal("accepted replayed answer")
	}
	f.write(t, otherClient, Message{Type: "connect", Machine: "a", Description: json.RawMessage(`{"type":"offer","sdp":"v=0"}`)})
	if got := f.read(t, otherClient); got.Code != "machine_busy" {
		t.Fatal("accepted concurrent attachment")
	}
	agent.CloseNow()
	if got := f.read(t, client); got.Type != "closed" {
		t.Fatal("disconnect not propagated")
	}
	f.write(t, client, Message{Type: "list"})
	if got := f.read(t, client); got.Machines[0].Online {
		t.Fatal("disconnected agent still online")
	}
}

func TestNegotiationExpiry(t *testing.T) {
	f := testServer(t)
	agent, client := f.dial(t, "alice-a"), f.dial(t, "alice-client")
	f.write(t, client, Message{Type: "connect", Machine: "a", Description: json.RawMessage(`{"type":"offer","sdp":"v=0"}`)})
	offer := f.read(t, agent)
	f.server.mu.Lock()
	f.server.connections[offer.ConnectionID].expires = time.Now().Add(-time.Second)
	f.server.mu.Unlock()
	f.server.expire()
	for _, ws := range []*websocket.Conn{agent, client} {
		if got := f.read(t, ws); got.Type != "closed" || got.Code != "negotiation_timeout" {
			t.Fatal("expired negotiation not canceled")
		}
	}
	f.write(t, agent, Message{Type: "answer", ConnectionID: offer.ConnectionID, Description: json.RawMessage(`{"type":"answer","sdp":"v=0"}`)})
	if got := f.read(t, agent); got.Code != "invalid_connection" {
		t.Fatal("accepted expired connection")
	}
}

func TestDuplicateAgentAndProtocolVersion(t *testing.T) {
	f := testServer(t)
	f.dial(t, "alice-a")
	ws, _, err := websocket.Dial(f.ctx, "wss"+strings.TrimPrefix(f.http.URL, "https")+"/v1/probe/signal", &websocket.DialOptions{
		HTTPClient: f.http.Client(), HTTPHeader: http.Header{"Authorization": []string{"Bearer " + f.tokens["alice-a"]}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	var message Message
	err = wsjson.Read(f.ctx, ws, &message)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatal("duplicate agent was not rejected")
	}
	client := f.dial(t, "alice-client")
	if err := wsjson.Write(f.ctx, client, Message{Version: Version + 1, Type: "list", RequestID: "bad-version"}); err != nil {
		t.Fatal(err)
	}
	err = wsjson.Read(f.ctx, client, &message)
	if websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatal("wrong protocol version accepted")
	}
}

func TestTerminalModeRequiresMatchingClient(t *testing.T) {
	f := testServer(t)
	agent, client := f.dial(t, "alice-a"), f.dial(t, "alice-client")
	f.write(t, agent, Message{Type: "register", Mode: "terminal"})
	if got := f.read(t, agent); got.Type != "registered" || got.Mode != "terminal" {
		t.Fatal("terminal mode was not registered")
	}
	f.write(t, client, Message{Type: "list"})
	if got := f.read(t, client); got.Machines[0].Mode != "terminal" {
		t.Fatal("terminal mode not advertised")
	}
	offer := Message{Type: "connect", Machine: "a", Description: json.RawMessage(`{"type":"offer","sdp":"v=0"}`)}
	f.write(t, client, offer)
	if got := f.read(t, client); got.Code != "mode_mismatch" {
		t.Fatal("message client attached to terminal agent")
	}
	offer.Mode = "terminal"
	f.write(t, client, offer)
	if got := f.read(t, agent); got.Type != "offer" || got.Mode != "terminal" {
		t.Fatal("terminal offer not routed")
	}
	f.write(t, agent, Message{Type: "register", Mode: "messages"})
	if got := f.read(t, agent); got.Code != "invalid_mode" {
		t.Fatal("agent changed mode while attached")
	}
	f.write(t, client, Message{Type: "register", Mode: "terminal"})
	if got := f.read(t, client); got.Code != "forbidden" {
		t.Fatal("client registered a terminal agent")
	}
}
