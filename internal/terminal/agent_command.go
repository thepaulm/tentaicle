package terminal

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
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
func AgentProgram(ctx context.Context, command string) Program {
	return agentProgram(ctx, AgentShell(), command)
}

func agentProgram(ctx context.Context, shell, command string) Program {
	flags := "-lic"
	if filepath.Base(shell) == "zsh" && os.Geteuid() != 0 {
		if account, err := user.Current(); err == nil {
			flags = zshAgentFlags(ctx, shell, account)
		}
	}
	return Program{Path: shell, Args: []string{flags, command}}
}

// zsh checks for user startup files after reading the system zshenv. Use -f
// to read that same system file with the login and interactive flags set,
// without running the new-user menu or sourcing the user's startup files.
func zshAgentFlags(ctx context.Context, shell string, account *user.User) string {
	env, err := environment(account, agentCommandProbeStart)
	if err != nil {
		return "-lic"
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-flic", `dotdir=${ZDOTDIR-$HOME}
		for file in .zshenv .zprofile .zshrc .zlogin; do
			[[ -e "$dotdir/$file" ]] && builtin exit 0
		done
		builtin exit 42`)
	cmd.Dir = account.HomeDir
	cmd.Env = env
	// Only use noninteractive zsh when the probe confirms there are no files.
	if err, ok := cmd.Run().(*exec.ExitError); ok && err.ExitCode() == 42 {
		return "-lc"
	}
	return "-lic"
}

var agentCommandProbeStart = Start{Term: "xterm-256color", Size: Size{Rows: 24, Cols: 80}}

// CheckAgentCommand checks a Program returned by AgentProgram under the same
// login shell profile and terminal environment used for sessions.
func CheckAgentCommand(ctx context.Context, program Program) error {
	shellName := filepath.Base(program.Path)
	name, err := simpleCommandName(program.Args[1])
	if err != nil {
		if shellName != "bash" {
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
	if shellName == "fish" {
		// fish's `command -v` finds only executables; `type -q` also finds functions.
		lookup = `type -q '` + name + `'; or exit 127`
	}
	probe := Program{Path: program.Path, Args: []string{program.Args[0], lookup}, Dir: program.Dir}
	session, err := Launch(probe, agentCommandProbeStart)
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
