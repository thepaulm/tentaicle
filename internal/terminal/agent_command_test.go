package terminal

import (
	"context"
	"os"
	"os/exec"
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

func TestAgentShellFallsBackToBashForShellsWithoutLic(t *testing.T) {
	for shell, want := range map[string]string{
		"/bin/zsh":               "/bin/zsh",
		"/usr/local/bin/fish":    "/usr/local/bin/fish",
		"/opt/homebrew/bin/bash": "/opt/homebrew/bin/bash",
		"/bin/sh":                "/bin/sh",
		"/bin/tcsh":              fallbackAgentShell,
		"/bin/csh":               fallbackAgentShell,
		"/usr/sbin/nologin":      fallbackAgentShell,
		"/usr/bin/git-shell":     fallbackAgentShell,
	} {
		if got := agentShellFor(shell); got != want {
			t.Errorf("agentShellFor(%q) = %q, want %q", shell, got, want)
		}
	}
	if program := AgentProgram("codex --yolo"); program.Path != AgentShell() || program.Args[len(program.Args)-1] != "codex --yolo" {
		t.Errorf("AgentProgram = %+v", program)
	}
}

func TestZshWithoutStartupFilesSkipsTheNewUserMenu(t *testing.T) {
	home := t.TempDir()
	if got := agentShellFlags("/bin/zsh", home); got != "-lc" {
		t.Errorf("zsh with no startup files: %q, want -lc", got)
	}
	if got := agentShellFlags("/bin/bash", home); got != "-lic" {
		t.Errorf("bash: %q, want -lic", got)
	}
	if err := os.WriteFile(filepath.Join(home, ".zprofile"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := agentShellFlags("/bin/zsh", home); got != "-lic" {
		t.Errorf("zsh with a .zprofile: %q, want -lic", got)
	}
}

func TestCheckAgentCommandInEachInstalledShell(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	const missing = "tentaicle-missing-agent-test-5ecebb"
	for _, name := range []string{"bash", "zsh", "fish", "sh", "dash", "ksh", "mksh"} {
		shell, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		t.Run(name, func(t *testing.T) {
			if err := checkAgentCommand(context.Background(), shell, "printf hello"); err != nil {
				t.Fatalf("printf not found by %s: %v", shell, err)
			}
			err := checkAgentCommand(context.Background(), shell, missing+" --flag")
			if err == nil || !strings.Contains(err.Error(), "not found") || !strings.Contains(err.Error(), "("+name+")") {
				t.Fatalf("expected missing agent error naming %s, got %v", name, err)
			}
		})
	}
}

func TestCheckAgentCommandLeavesOtherShellsSyntaxToThem(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	const fishOnly = "begin; codex; end ("
	if err := checkAgentCommand(context.Background(), "/bin/bash", fishOnly); err == nil || !strings.Contains(err.Error(), "invalid --agent shell command") {
		t.Fatalf("Bash should refuse what it can't parse, got %v", err)
	}
	if err := checkAgentCommand(context.Background(), "/usr/bin/fish", fishOnly); err != nil {
		t.Fatalf("another shell's syntax should be left to it, got %v", err)
	}
}
