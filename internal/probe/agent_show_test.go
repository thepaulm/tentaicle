package probe

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

func TestLocalAgentInventoryAndSelection(t *testing.T) {
	// Keep the state tree short enough for macOS Unix socket addresses.
	home, err := os.MkdirTemp("/tmp", "tentaicle-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", home)
	base, err := auth.DefaultStateDir()
	if err != nil {
		t.Fatal(err)
	}
	save := func(dir, data string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "agent.json"), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	active := filepath.Join(base, "agents", "active")
	save(active, `{"role":"agent","name":"active","id":"test-active"}`)
	save(base, `{"role":"agent","name":"old","id":"test-old"}`)
	legacy := filepath.Join(base, "legacy")
	save(legacy, `{"role":"agent","name":"legacy","id":"test-legacy"}`)
	save(filepath.Join(base, "agents", "pending"), `{"role":"agent","name":"pending"}`)

	stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(legacy, "agent.sock"), Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	stale.SetUnlinkOnClose(false)
	if err := stale.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := runningAgentStateDir(t.Context()); err == nil || !strings.Contains(err.Error(), "no local agent is running") {
		t.Fatalf("select with none running: %v", err)
	}

	host := terminal.NewHost(t.Context(), terminal.Program{})
	defer host.Close()
	endpoint, err := terminal.ListenLocal(t.Context(), active, host, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()

	check := func(all bool, want string) {
		t.Helper()
		var out bytes.Buffer
		if err := showAgents(t.Context(), &out, all); err != nil {
			t.Fatal(err)
		}
		if out.String() != want {
			t.Fatalf("show agents (all=%t) = %q, want %q", all, out.String(), want)
		}
	}
	check(false, "AGENT\tSTATUS\nactive\trunning\n")
	check(true, "AGENT\tSTATUS\nactive\trunning\nlegacy\tstopped\nold\tstopped\n")
	if dir, err := runningAgentStateDir(t.Context()); err != nil || dir != active {
		t.Fatalf("select with one running: %q, %v", dir, err)
	}

	second, err := terminal.ListenLocal(t.Context(), base, host, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err := runningAgentStateDir(t.Context()); err == nil || !strings.Contains(err.Error(), "multiple local agents are running") {
		t.Fatalf("select with multiple running: %v", err)
	}
}
