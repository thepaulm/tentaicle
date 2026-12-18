package terminal

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"
)

// fallbackAgentShell runs --agent commands when the account's login shell
// can't take "-lic" (csh, tcsh, nologin, an unknown program).
const fallbackAgentShell = "/bin/bash"

// agentShells are the login shells that accept "-l -i -c <command>".
var agentShells = map[string]bool{
	"bash": true, "zsh": true, "fish": true, "sh": true, "dash": true,
	"ash": true, "ksh": true, "mksh": true, "oksh": true, "yash": true,
}

// AgentShell is the shell that runs --agent commands: the account's login
// shell when it takes "-lic", else Bash.
func AgentShell() string {
	account, err := user.Current()
	if err != nil {
		return fallbackAgentShell
	}
	return agentShellFor(loginShell(account))
}

func agentShellFor(shell string) string {
	if agentShells[filepath.Base(shell)] {
		return shell
	}
	return fallbackAgentShell
}

// AgentProgram runs command as an interactive login shell does, so it finds
// the PATH and aliases the account set up for that shell.
func AgentProgram(command string) Program {
	shell := AgentShell()
	return Program{Path: shell, Args: []string{agentShellFlags(shell, homeDir()), command}}
}

// agentShellFlags are "-lic", except for zsh in an account with no zsh startup
// files: interactive zsh then runs zsh-newuser-install, which waits for a
// keypress before the command runs. With no files there's nothing interactive
// to load, so a login shell alone finds the same commands.
func agentShellFlags(shell, home string) string {
	if filepath.Base(shell) != "zsh" || home == "" {
		return "-lic"
	}
	for _, name := range []string{".zshenv", ".zprofile", ".zshrc", ".zlogin"} {
		if _, err := os.Stat(filepath.Join(home, name)); err == nil {
			return "-lic"
		}
	}
	return "-lc"
}

func homeDir() string {
	account, err := user.Current()
	if err != nil {
		return ""
	}
	return account.HomeDir
}

// CheckAgentCommand looks up a simple command under the same login shell
// profile and terminal environment used for sessions.
func CheckAgentCommand(ctx context.Context, command string) error {
	return checkAgentCommand(ctx, AgentShell(), command)
}

func checkAgentCommand(ctx context.Context, shell, command string) error {
	name, err := simpleCommandName(command)
	if err != nil {
		if filepath.Base(shell) != "bash" {
			// Another shell's syntax; let that shell read it.
			return nil
		}
		return fmt.Errorf("invalid --agent shell command: %w", err)
	}
	if name == "" {
		return nil
	}
	// Pass the command name as data. In particular, do not evaluate any
	// argument expansions or invoke the agent during startup. The name has no
	// quotes, backslashes or expansions, so single quotes keep it literal in
	// every supported shell.
	lookup := `command -v '` + name + `' >/dev/null || exit 127`
	if filepath.Base(shell) == "fish" {
		// fish's `command -v` finds only executables; `type -q` also finds functions.
		lookup = `type -q '` + name + `'; or exit 127`
	}
	probe := Program{Path: shell, Args: []string{agentShellFlags(shell, homeDir()), lookup}}
	session, err := Launch(probe, Start{Term: "xterm-256color", Size: Size{Rows: 24, Cols: 80}})
	if err != nil {
		return fmt.Errorf("check --agent command: %w", err)
	}
	drained := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, session.PTY)
		close(drained)
	}()
	defer func() {
		session.Close()
		<-drained
	}()
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	shellName := filepath.Base(shell)
	select {
	case <-ctx.Done():
		return fmt.Errorf("check --agent command %q: %w", name, ctx.Err())
	case <-session.Done():
		switch code := session.ExitCode(); code {
		case 0:
			return nil
		case 127:
			return fmt.Errorf("--agent command %q was not found by the remote account's login shell (%s)", name, shellName)
		default:
			return fmt.Errorf("%s exited with status %d while checking --agent command %q", shellName, code, name)
		}
	}
}

// simpleCommandName is the command a single simple command runs, or "" when
// command is anything else (a pipeline, a list, an expansion), which isn't
// checked. It's parsed as Bash.
func simpleCommandName(command string) (string, error) {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return "", err
	}
	if len(file.Stmts) != 1 {
		return "", nil
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 || len(call.Assigns) != 0 {
		return "", nil
	}
	name := call.Args[0].Lit()
	if name == "" || strings.ContainsAny(name, "\\*?[]{}~'\"") || strings.HasPrefix(name, "-") {
		return "", nil
	}
	return name, nil
}
