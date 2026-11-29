package probe

import (
	"bytes"
	"context"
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

	"github.com/pion/webrtc/v4"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

func TestRegistryAgentAcceptsSuccessiveTerminalClients(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	t.Setenv("TERM", "xterm-256color")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	dir := t.TempDir()
	config := registry.Config{}
	for _, role := range []string{"agent", "client"} {
		token := rand.Text() + rand.Text()
		hash := sha256.Sum256([]byte(token))
		credential := registry.Credential{User: "test", Role: role, TokenHash: hex.EncodeToString(hash[:])}
		if role == "agent" {
			credential.Machine = "remote-test"
		}
		config.Credentials = append(config.Credentials, credential)
		if err := os.WriteFile(filepath.Join(dir, role+".token"), []byte(token), 0600); err != nil {
			t.Fatal(err)
		}
	}
	coordinator, err := registry.New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewTLSServer(coordinator)
	t.Cleanup(server.Close)
	ca := filepath.Join(dir, "ca.crt")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	logs := &safeLog{}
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
		agentDone <- runRegistry(ctx, registryOptions{
			origin: server.URL, tokenFile: filepath.Join(dir, "agent.token"), caFile: ca,
			register: "remote-test", terminal: true,
			program: terminal.Program{Path: "/bin/bash", Args: []string{"--noprofile", "--norc", "-i"}},
		}, logger)
	}()
	t.Cleanup(func() { cancel(); <-agentDone })
	clientToken := filepath.Join(dir, "client.token")
	inventory, _, err := registry.Dial(ctx, server.URL, clientToken, ca)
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
			// Wait for the new registration as well as available presence. The
			// old socket can briefly appear idle while its teardown completes.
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
	for attempt := 0; attempt < 3; attempt++ {
		t.Logf("attachment %d", attempt+1)
		waitAvailable(attempt + 1)
		ws, _, err := registry.Dial(ctx, server.URL, clientToken, ca)
		if err != nil {
			t.Fatal(err)
		}
		peer, err := newPeer(ctx, webrtc.Configuration{}, true, false, true, logger)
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
		if attempt == 1 {
			command, expected = "printf '\\nSAVED:%s\\n' \"$REGISTRY_PERSIST\"; exit\n", "\r\nSAVED:kept\r\n"
		} else if attempt == 2 {
			command, expected = "printf '\\nFRESH:%s\\n' \"$REGISTRY_PERSIST\"; exit\n", "\r\nFRESH:\r\n"
		}
		if _, err := io.WriteString(master, command); err != nil {
			t.Fatal(err)
		}
		expectTTY(t, master, expected)
		if attempt == 0 {
			if _, err := master.Write([]byte{0x02, 'd'}); err != nil {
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
		stopClient()
		peer.Close()
		ws.CloseNow()
	}
	waitAvailable(4)
}
