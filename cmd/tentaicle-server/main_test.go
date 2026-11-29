package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/thepaulm/tentaicle/internal/registry"
)

func TestInitializedCredentialsAndCertificates(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := initialize(dir, "remote-test", "localhost,127.0.0.1", ""); err != nil {
		t.Fatal(err)
	}
	configBytes, err := registry.ReadPrivateFile(filepath.Join(dir, "registry.json"))
	if err != nil {
		t.Fatal(err)
	}
	token, err := registry.ReadPrivateFile(filepath.Join(dir, "client.token"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(configBytes), strings.TrimSpace(string(token))) {
		t.Fatal("registry persisted plaintext authentication token")
	}
	if err := initialize(dir, "replacement", "localhost", ""); err == nil {
		t.Fatal("initialization overwrote existing credentials")
	}
	unchanged, err := os.ReadFile(filepath.Join(dir, "client.token"))
	if err != nil || string(unchanged) != string(token) {
		t.Fatal("failed initialization changed credential")
	}
	var config registry.Config
	if err := json.Unmarshal(configBytes, &config); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	handler, err := registry.New(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := tls.LoadX509KeyPair(filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key"))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(handler)
	server.TLS = &tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{certificate}}
	server.StartTLS()
	defer server.Close()
	ws, ready, err := registry.Dial(ctx, server.URL, filepath.Join(dir, "client.token"), filepath.Join(dir, "ca.crt"))
	if err != nil {
		t.Fatal(err)
	}
	defer ws.CloseNow()
	if ready.Type != "ready" {
		t.Fatal("initialized client could not authenticate over generated TLS")
	}
}
