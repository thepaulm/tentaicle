package terminal

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckAgentCommandBeforeLaunch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	const missing = "tentaicle-missing-agent-test-5ecebb"
	if err := CheckAgentCommand(context.Background(), missing+" --flag 'an argument'"); err == nil || !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected missing agent error, got %v", err)
	}
	marker := filepath.Join(t.TempDir(), "executed")
	if err := CheckAgentCommand(context.Background(), `printf '%s' "$(touch '`+marker+`')"`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the preflight evaluated an argument")
	}
	if err := CheckAgentCommand(context.Background(), missing+" || printf 'fallback'"); err != nil {
		t.Fatalf("compound command was checked as a single executable: %v", err)
	}
}
