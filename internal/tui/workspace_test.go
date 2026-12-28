package tui

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/probe"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

func TestWorkspaceKeepsBackgroundTerminalAttached(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	alpha := terminal.NewHost(ctx, terminal.Program{Path: "/bin/sh"})
	defer alpha.Close()
	beta := terminal.NewHost(ctx, terminal.Program{Path: "/bin/sh"})
	defer beta.Close()
	client := terminalFixture{hosts: map[string]*terminal.Host{"alpha": alpha, "beta": beta}}
	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	screen.SetSize(110, 22)
	work := workspace{results: make(chan sessionResult, maxConnections)}
	done := make(chan error, 1)
	go func() { defer close(done); done <- work.run(ctx, screen, client) }()
	defer func() {
		cancel()
		if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
			t.Error(err)
		}
	}()

	post := func(event tcell.Event) {
		t.Helper()
		for {
			if err := screen.PostEvent(event); err == nil {
				return
			} else if !errors.Is(err, tcell.ErrEventQFull) || ctx.Err() != nil {
				t.Fatal(err)
			}
			time.Sleep(time.Millisecond)
		}
	}
	press := func(k tcell.Key) { post(tcell.NewEventKey(k, 0, 0)) }
	typeText := func(text string) {
		for _, r := range text {
			post(tcell.NewEventKey(tcell.KeyRune, r, 0))
		}
	}
	waitFor := func(want string) {
		t.Helper()
		deadline := time.Now().Add(7 * time.Second)
		for {
			var screenText strings.Builder
			for y := range 22 {
				for x := range 110 {
					content, _, _ := screen.Get(x, y)
					screenText.WriteString(content)
				}
				screenText.WriteByte('\n')
			}
			if strings.Contains(screenText.String(), want) {
				return
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				t.Fatalf("waiting for %q, screen:\n%s", want, screenText.String())
			}
			time.Sleep(10 * time.Millisecond)
		}
	}

	waitFor("alpha")
	press(tcell.KeyEnter)
	typeText("one")
	press(tcell.KeyEnter)
	waitFor("alpha / one  ·  Connected")

	// Release the first shell's output only once the second has focus.
	gate := filepath.Join(t.TempDir(), "produce-output")
	post(tcell.NewEventPaste(true))
	typeText(fmt.Sprintf("VALUE=alpha; (while [ ! -f '%s' ]; do sleep 0.1; done; printf '\\nBG_%%s\\n' READY) &", gate))
	post(tcell.NewEventPaste(false))
	press(tcell.KeyEnter)
	press(tcell.KeyCtrlB)
	typeText("h")
	waitFor("REMOTES")
	press(tcell.KeyDown)
	press(tcell.KeyEnter)
	typeText("two")
	press(tcell.KeyEnter)
	waitFor("beta / two  ·  Connected")
	sidebar := bodyWidth(110, true) + 1
	_, activeStyle, _ := screen.Get(sidebar, 3)
	_, activeBackground, _ := activeStyle.Decompose()
	_, inactiveStyle, _ := screen.Get(sidebar, 1)
	_, inactiveBackground, _ := inactiveStyle.Decompose()
	if activeBackground != tcell.Color84 || inactiveBackground == tcell.Color84 {
		t.Fatalf("sidebar backgrounds for active and inactive sessions: %v and %v", activeBackground, inactiveBackground)
	}
	waitFor("Active")

	typeText("trap 'exit 0' TERM; VALUE=beta; printf '\\nSECOND_%s\\n' READY")
	press(tcell.KeyEnter)
	waitFor("SECOND_READY")
	if err := os.WriteFile(gate, nil, 0600); err != nil {
		t.Fatal(err)
	}
	press(tcell.KeyCtrlB)
	press(tcell.KeyUp)
	waitFor("alpha / one  ·  Connected")
	waitFor("BG_READY")
	typeText("printf '\\nFIRST:%s\\n' \"$VALUE\"")
	press(tcell.KeyEnter)
	waitFor("FIRST:alpha")

	press(tcell.KeyCtrlB)
	typeText("s")
	waitFor("Enter Open · Esc Back")
	press(tcell.KeyDown)
	press(tcell.KeyEnter)
	waitFor("beta / two  ·  Connected")
	press(tcell.KeyCtrlB)
	typeText("d")
	waitFor("Detached from beta / two")
	if got := alpha.Sessions(); len(got) != 1 || got[0].State != "attached remotely" {
		t.Fatalf("first remote should still be attached: %+v", got)
	}
	if got := beta.Sessions(); len(got) != 1 || got[0].State != "detached" {
		t.Fatalf("second remote should be detached: %+v", got)
	}
	// End the detached session through the machine's session list.
	waitFor("REMOTES")
	typeText("r")
	waitFor("1 detached")
	press(tcell.KeyDown)
	press(tcell.KeyEnter)
	waitFor("Search sessions")
	press(tcell.KeyDelete)
	waitFor("End session?")
	waitFor("Machine: beta")
	waitFor("Session: two")
	press(tcell.KeyEnter)
	press(tcell.KeyEscape)
	waitFor("Search sessions")
	if got := beta.Sessions(); len(got) != 1 || got[0].State != "detached" {
		t.Fatalf("canceling should preserve the detached session: %+v", got)
	}
	typeText("x")
	waitFor("End session?")
	// Another session on the same machine can appear during confirmation.
	detach := make(chan terminal.DisplayInput)
	close(detach)
	if err := client.OpenSession(ctx, "beta", terminal.Start{Action: "new", Name: "keep"}, terminal.Display{
		Size: terminal.Size{Rows: 24, Cols: 80}, Input: detach, Output: io.Discard,
	}); err != nil {
		t.Fatal(err)
	}
	typeText("y")
	waitFor("Ended beta / two")
	states := make(map[string]string)
	for _, session := range beta.Sessions() {
		states[session.Name] = session.State
	}
	if len(states) != 2 || states["two"] != "exited" || states["keep"] != "detached" {
		t.Fatalf("confirmation should end only the selected session: %v", states)
	}
	press(tcell.KeyCtrlB)
	press(tcell.KeyDown)
	waitFor("alpha / one  ·  Connected")
	press(tcell.KeyCtrlB)
	typeText("h")
	typeText("q")
	waitFor("Detach 1 session(s) and quit?")
	typeText("y")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal("workspace did not quit")
	}
	if got := alpha.Sessions(); len(got) != 1 || got[0].State != "detached" {
		t.Fatalf("quitting should detach the remaining remote: %+v", got)
	}
}

type terminalFixture struct {
	hosts map[string]*terminal.Host
}

func (fixture terminalFixture) Inventory(context.Context) ([]probe.MachineSessions, error) {
	var machines []probe.MachineSessions
	for name, host := range fixture.hosts {
		machine := probe.MachineSessions{Machine: registry.Machine{Name: name, Online: true, Mode: "terminal"}}
		for _, session := range host.Sessions() {
			machine.Sessions = append(machine.Sessions, registry.SessionSummary{
				ID: session.ID, Name: session.Name, State: session.State, Created: session.Created,
			})
		}
		machines = append(machines, machine)
	}
	return machines, nil
}

func (fixture terminalFixture) OpenSession(ctx context.Context, machine string, start terminal.Start, display terminal.Display) error {
	return fixture.withTerminal(ctx, machine, func(ctx context.Context, wire terminal.Wire) error {
		conn := terminal.RemoteConnection{Context: ctx, Wire: wire}
		return terminal.RunDisplay(ctx, conn, nil, start, display)
	})
}

func (fixture terminalFixture) TerminateSession(ctx context.Context, machine, sessionID string) error {
	return fixture.withTerminal(ctx, machine, func(ctx context.Context, wire terminal.Wire) error {
		_, err := terminal.RequestSessions(ctx, wire, terminal.Start{Action: "terminate", Target: sessionID})
		return err
	})
}

func (fixture terminalFixture) RemoveOfflineMachine(context.Context, registry.Machine) error {
	return errors.New("fixture machine is online")
}

func (fixture terminalFixture) withTerminal(ctx context.Context, machine string, run func(context.Context, terminal.Wire) error) error {
	ctx, cancel := context.WithCancel(ctx)
	clientToAgent, agentToClient := make(chan []byte, 16), make(chan []byte, 16)
	hostDone := make(chan struct{})
	go func() {
		defer close(hostDone)
		_ = fixture.hosts[machine].Attach(ctx, fixtureWire{agentToClient, clientToAgent})
	}()
	defer func() { cancel(); <-hostDone }()
	return run(ctx, fixtureWire{clientToAgent, agentToClient})
}

type fixtureWire struct {
	out chan<- []byte
	in  <-chan []byte
}

func (wire fixtureWire) Send(ctx context.Context, data []byte) error {
	select {
	case wire.out <- data:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (wire fixtureWire) Receive(ctx context.Context) ([]byte, error) {
	select {
	case data := <-wire.in:
		return data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
