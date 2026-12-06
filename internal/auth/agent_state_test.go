package auth

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultAgentStateDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	base, err := DefaultStateDir()
	if err != nil {
		t.Fatal(err)
	}
	save := func(dir, name string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := saveState(dir, LocalState{Role: "agent", Origin: "https://registry.example", Name: name}); err != nil {
			t.Fatal(err)
		}
	}
	choose := func(name, want string) {
		t.Helper()
		if dir, err := DefaultAgentStateDir(name); err != nil || dir != want {
			t.Fatalf("DefaultAgentStateDir(%q) = %q, %v; want %q", name, dir, err, want)
		}
	}

	choose("", filepath.Join(base, "agents", agentDirectoryName(SafeDeviceName())))

	homearchy := filepath.Join(base, "agents", "homearchy")
	choose("homearchy", homearchy)
	if _, err := DefaultAgentStateDir("../homearchy"); err == nil {
		t.Fatal("accepted a name containing a path separator")
	}

	save(homearchy, "homearchy")
	choose("", homearchy)
	choose("homearchy", homearchy)

	upper, err := DefaultAgentStateDir("Homearchy")
	if err != nil || strings.EqualFold(upper, homearchy) {
		t.Fatalf("case-distinct identities would collide: %q, %v", upper, err)
	}
	save(upper, "Homearchy")
	if _, err := DefaultAgentStateDir(""); err == nil || !strings.Contains(err.Error(), "specify --name") {
		t.Fatalf("expected an ambiguous-name error, got %v", err)
	}
	choose("Homearchy", upper)
	choose("homearchy", homearchy)

	save(base, "office-pc")
	choose("office-pc", base)
	choose("homearchy", homearchy)

	manual := filepath.Join(base, "manual")
	save(manual, "manual")
	choose("manual", manual)
}
