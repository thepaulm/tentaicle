package probe

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/pion/webrtc/v4"
	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

func TestRegistryAgentAcceptsSuccessiveTerminalClients(t *testing.T) {
	for _, approved := range []bool{false, true} {
		name := "test-token"
		if approved {
			name = "approved-identity"
		}
		t.Run(name, func(t *testing.T) { testRegistryTerminalClients(t, approved) })
	}
}

func testRegistryTerminalClients(t *testing.T, approved bool) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	t.Setenv("TERM", "xterm-256color")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	dir := t.TempDir()
	config := registry.Config{}
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authority := &approvedAuthority{key: key, tokens: map[string]registry.Credential{}}
	tokens := map[string]string{}
	for _, role := range []string{"agent", "client"} {
		token := rand.Text() + rand.Text()
		hash := sha256.Sum256([]byte(token))
		credential := registry.Credential{User: "test", Role: role, TokenHash: hex.EncodeToString(hash[:])}
		credential.ID = role + "-identity"
		authority.tokens[token] = credential
		tokens[role] = token
		if role == "agent" {
			credential.Machine = "remote-test"
		}
		authority.tokens[token] = credential
		config.Credentials = append(config.Credentials, credential)
		if err := os.WriteFile(filepath.Join(dir, role+".token"), []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
	}
	var coordinator *registry.Server
	if approved {
		coordinator, err = registry.NewAuthenticated(ctx, nil, authority)
	} else {
		coordinator, err = registry.New(ctx, config)
	}
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(coordinator)
	authority.origin = server.URL
	t.Cleanup(server.Close)
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	logs := &safeLog{}
	accounts := map[string]*auth.Client{}
	if approved {
		for _, role := range []string{"agent", "client"} {
			account, err := auth.NewClient(server.URL, filepath.Join(dir, role), role, ca)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(account.Close)
			identity := authority.tokens[tokens[role]]
			state := auth.LocalState{Origin: server.URL, Role: role, ID: identity.ID, User: identity.User, Name: identity.Machine, Tokens: auth.Tokens{Access: tokens[role], Expires: time.Now().Add(time.Hour).Unix()}}
			data, err := json.Marshal(state)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(account.Dir, role+".json"), data, 0600); err != nil {
				t.Fatal(err)
			}
			accounts[role] = account
		}
	}
	logger := log.New(logs, "", 0)
	defer func() {
		if t.Failed() {
			logs.mu.Lock()
			defer logs.mu.Unlock()
			t.Log(logs.Buffer.String())
		}
	}()
	agentDone := make(chan error, 1)
	go func() {
		options := registryOptions{
			origin: server.URL, tokenFile: filepath.Join(dir, "agent.token"), caFile: ca,
			register: "remote-test", terminal: true,
			program: terminal.Program{Path: "/bin/bash", Args: []string{"--noprofile", "--norc", "-i"}},
		}
		if approved {
			options.account = accounts["agent"]
			options.tokenFile = ""
		}
		agentDone <- runRegistry(ctx, options, logger)
	}()
	t.Cleanup(func() { cancel(); <-agentDone })
	clientToken := filepath.Join(dir, "client.token")
	dialClient := func() (*websocket.Conn, registry.Message, error) {
		if approved {
			return registry.DialAccess(ctx, server.URL, tokens["client"], accounts["client"].HTTP)
		}
		return registry.Dial(ctx, server.URL, clientToken, ca)
	}
	inventory, _, err := dialClient()
	if err != nil {
		t.Fatal(err)
	}
	defer inventory.CloseNow()
	waitAvailable := func(registrations int) {
		t.Helper()
		for {
			if err := writeSignal(ctx, inventory, registry.Message{Type: "list", RequestID: "list"}); err != nil {
				t.Fatal(err)
			}
			message, err := readSignal(ctx, inventory)
			if err != nil {
				t.Fatal(err)
			}
			// The test registry still uses a fresh socket after each attachment.
			if approved {
				registrations = 1
			}
			logs.mu.Lock()
			registered := bytes.Count(logs.Buffer.Bytes(), []byte(`registered machine "remote-test"`)) >= registrations
			logs.mu.Unlock()
			if registered && len(message.Machines) == 1 && message.Machines[0].Online && !message.Machines[0].Busy && message.Machines[0].Mode == "terminal" {
				return
			}
			select {
			case <-ctx.Done():
				t.Fatal("agent did not become available again")
			case <-time.After(20 * time.Millisecond):
			}
		}
	}
	open := func() (*websocket.Conn, *probePeer, peerChannel) {
		t.Helper()
		ws, _, err := dialClient()
		if err != nil {
			t.Fatal(err)
		}
		peer, err := newPeer(ctx, webrtc.Configuration{}, true, false, true, logger, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(peer.Close)
		t.Cleanup(func() { ws.CloseNow() })
		dc, err := peer.pc.CreateDataChannel("tentaicle-terminal-v1", nil)
		if err != nil {
			t.Fatal(err)
		}
		peer.setup(dc)
		offer, err := peer.pc.CreateOffer(nil)
		if err != nil {
			t.Fatal(err)
		}
		local, err := localDescription(ctx, peer.pc, offer)
		if err != nil {
			t.Fatal(err)
		}
		payload, err := json.Marshal(local)
		if err != nil {
			t.Fatal(err)
		}
		if err := writeSignal(ctx, ws, registry.Message{Type: "connect", RequestID: "connect", Machine: "remote-test", Mode: "terminal", Description: payload}); err != nil {
			t.Fatal(err)
		}
		answer, err := readSignal(ctx, ws)
		if err != nil {
			t.Fatal(err)
		}
		var description webrtc.SessionDescription
		if err := json.Unmarshal(answer.Description, &description); err != nil {
			t.Fatal(err)
		}
		if err := peer.pc.SetRemoteDescription(description); err != nil {
			t.Fatal(err)
		}
		var channel peerChannel
		select {
		case channel = <-peer.ready:
		case err := <-peer.failures:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("registry terminal connection timed out")
		}
		if approved {
			if err := auth.AuthorizeClient(ctx, channel.terminal, answer.Grant); err != nil {
				t.Fatal(err)
			}
		}
		return ws, peer, channel
	}
	for attempt := 0; attempt < 3; attempt++ {
		t.Logf("attachment %d", attempt+1)
		waitAvailable(attempt + 1)
		ws, peer, channel := open()
		master, slave := localTTY(t)
		clientCtx, stopClient := context.WithCancel(ctx)
		done := make(chan error, 1)
		finished := make(chan struct{})
		registryReadDone := make(chan struct{})
		// Match the CLI's coordinator-loss cancellation while receiving terminal
		// frames, including final acknowledgments racing WebSocket closure.
		go func() {
			defer close(registryReadDone)
			for {
				if _, err := readSignal(clientCtx, ws); err != nil {
					stopClient()
					return
				}
			}
		}()
		go func() { defer close(finished); done <- terminal.Client(clientCtx, channel.terminal, slave, slave) }()
		t.Cleanup(func() { stopClient(); <-finished; <-registryReadDone })
		command, expected := "export REGISTRY_PERSIST=kept; printf '\\nFIRST_READY\\n'\n", "\r\nFIRST_READY\r\n"
		if attempt == 0 && approved {
			command = "printf '\\033[>3u'; " + command
		}
		if attempt == 1 {
			command, expected = "printf '\\nSAVED:%s\\n' \"$REGISTRY_PERSIST\"; exit\n", "\r\nSAVED:kept\r\n"
		} else if attempt == 2 {
			command, expected = "printf '\\nFRESH:%s\\n' \"$REGISTRY_PERSIST\"; exit\n", "\r\nFRESH:\r\n"
		}
		if _, err := io.WriteString(master, command); err != nil {
			t.Fatal(err)
		}
		expectTTY(t, master, expected)
		if attempt == 0 && approved {
			listWS, listPeer, listChannel := open()
			sessions, err := terminal.RequestSessions(ctx, listChannel.terminal, terminal.Start{Action: "list"})
			if err != nil {
				t.Fatal(err)
			}
			if len(sessions) != 1 || sessions[0].State != "attached remotely" {
				t.Fatalf("unexpected live session inventory: %+v", sessions)
			}
			listPeer.Close()
			listWS.CloseNow()
		}
		if attempt == 0 {
			detach := "\x02d"
			if approved {
				// Ctrl+B, B release, Ctrl release, and d in extended keyboard mode.
				detach = "\x1b[98;5:1u\x1b[98;5:3u\x1b[57442;1:3u\x1b[100;1u"
			}
			if _, err := io.WriteString(master, detach); err != nil {
				t.Fatal(err)
			}
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("client did not exit")
		}
		if attempt == 0 && approved {
			expectTTY(t, master, "\x1b[<1u")
		}
		stopClient()
		peer.Close()
		ws.CloseNow()
	}
	waitAvailable(4)
	if approved {
		options := registryOptions{origin: server.URL, machine: "remote-test", terminal: true, account: accounts["client"]}
		dial := func(attempt context.Context) (terminal.RemoteConnection, error) {
			return redialTerminal(ctx, attempt, options, logger)
		}
		first, err := dial(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer first.Close()
		master, slave := localTTY(t)
		actual := make(chan error, 1)
		go func() {
			actual <- terminal.ReconnectingClient(ctx, first, dial, slave, slave, terminal.Start{Action: "new", Name: "recover"})
		}()
		if _, err := io.WriteString(master, "RECOVERY=kept; printf '\\nREADY_TO_DROP\\n'; sleep 1; printf '\\nRECOVERY:%s\\n' \"$RECOVERY\"\n"); err != nil {
			t.Fatal(err)
		}
		expectTTY(t, master, "\r\nREADY_TO_DROP\r\n")
		first.Close()
		expectTTY(t, master, "\r\nRECOVERY:kept\r\n")
		if _, err := io.WriteString(master, "exit\n"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-actual:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("reconnected terminal did not deliver program exit")
		}
	}
}
