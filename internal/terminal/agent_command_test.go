package terminal

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
)

func TestCheckAgentCommandBeforeLaunch(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	const missing = "tentaicle-missing-agent-test-5ecebb"
	ctx := context.Background()
	if err := CheckAgentCommand(ctx, AgentProgram(ctx, missing+" --flag 'an argument'")); err == nil || !strings.Contains(err.Error(), missing) || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("expected missing agent error, got %v", err)
	}
	marker := filepath.Join(t.TempDir(), "executed")
	if err := CheckAgentCommand(ctx, AgentProgram(ctx, `printf '%s' "$(touch '`+marker+`')"`)); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("the preflight evaluated an argument")
	}
	if err := CheckAgentCommand(ctx, AgentProgram(ctx, missing+" || printf 'fallback'")); err != nil {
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
	if program := AgentProgram(context.Background(), "codex --yolo"); program.Path != AgentShell() || program.Args[len(program.Args)-1] != "codex --yolo" {
		t.Errorf("AgentProgram = %+v", program)
	}
}

func TestZshAgentFlagsUseRelocatedStartupFiles(t *testing.T) {
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is unavailable")
	}
	home := t.TempDir()
	dotdir := filepath.Join(home, "custom config")
	if err := os.Mkdir(dotdir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Set ZDOTDIR before starting zsh, as the system zshenv does before
	// zsh checks for user files. Leave the inherited process environment alone.
	shell := filepath.Join(home, "zsh")
	if err := os.Symlink(zsh, shell+".real"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shell, []byte("#!/bin/sh\nexport ZDOTDIR=\"$HOME/custom config\"\nexec \"$0.real\" \"$@\"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	account := &user.User{HomeDir: home}
	ctx := context.Background()
	if got := zshAgentFlags(ctx, shell, account); got != "-lc" {
		t.Errorf("zsh with no startup files: %q, want -lc", got)
	}
	if err := os.WriteFile(filepath.Join(dotdir, ".zshrc"), []byte("alias review-agent='printf found-agent'\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	flags := zshAgentFlags(ctx, shell, account)
	if flags != "-lic" {
		t.Fatalf("zsh with a relocated .zshrc: %q, want -lic", flags)
	}
	cmd := exec.CommandContext(ctx, shell, flags, "review-agent")
	cmd.Dir = home
	cmd.Env, err = environment(account, agentCommandProbeStart)
	if err != nil {
		t.Fatal(err)
	}
	if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "found-agent") {
		t.Fatalf("relocated alias: %s (%v)", output, err)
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
			ctx := context.Background()
			if err := CheckAgentCommand(ctx, agentProgram(ctx, shell, "printf hello")); err != nil {
				t.Fatalf("printf not found by %s: %v", shell, err)
			}
			err := CheckAgentCommand(ctx, agentProgram(ctx, shell, missing+" --flag"))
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
	ctx := context.Background()
	if err := CheckAgentCommand(ctx, agentProgram(ctx, "/bin/bash", fishOnly)); err == nil || !strings.Contains(err.Error(), "invalid --agent shell command") {
		t.Fatalf("Bash should refuse what it can't parse, got %v", err)
	}
	if err := CheckAgentCommand(ctx, agentProgram(ctx, "/usr/bin/fish", fishOnly)); err != nil {
		t.Fatalf("another shell's syntax should be left to it, got %v", err)
	}
}
