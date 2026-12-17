package terminal

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"mvdan.cc/sh/v3/syntax"
)

// CheckAgentCommand looks up a simple command under the same Bash profile
// and terminal environment used for sessions.
func CheckAgentCommand(ctx context.Context, command string) error {
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(command), "")
	if err != nil {
		return fmt.Errorf("invalid --agent shell command: %w", err)
	}
	if len(file.Stmts) != 1 {
		return nil
	}
	call, ok := file.Stmts[0].Cmd.(*syntax.CallExpr)
	if !ok || len(call.Args) == 0 || len(call.Assigns) != 0 {
		return nil
	}
	name := call.Args[0].Lit()
	if name == "" || strings.ContainsAny(name, "\\*?[]{}~") {
		return nil
	}

	// Pass the command name as data. In particular, do not evaluate any
	// argument expansions or invoke the agent during startup.
	probe := Program{Path: "/bin/bash", Args: []string{
		"-lic", `if builtin type -t -- "$1" >/dev/null; then builtin exit 0; else builtin exit 127; fi`,
		"tentaicle", name,
	}}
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
	select {
	case <-ctx.Done():
		return fmt.Errorf("check --agent command %q: %w", name, ctx.Err())
	case <-session.Done():
		switch code := session.ExitCode(); code {
		case 0:
			return nil
		case 127:
			return fmt.Errorf("--agent command %q was not found by the remote account's Bash login shell", name)
		default:
			return fmt.Errorf("Bash exited with status %d while checking --agent command %q", code, name)
		}
	}
}
