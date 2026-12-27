package tui

import (
	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/registry"
)

type endRequest struct {
	machine string
	id      string
	label   string
}

func endKey(key *tcell.EventKey) bool {
	return key.Modifiers() == 0 && (key.Key() == tcell.KeyDelete || key.Key() == tcell.KeyRune && key.Rune() == 'x')
}

func (work *workspace) promptEnd(machine string, session *registry.SessionSummary) {
	switch {
	case work.ending != nil:
		work.home.notice = "Waiting for the previous session to end."
	case work.home.stale != nil:
		work.home.notice = "Waiting for a fresh registry inventory."
	case session == nil:
		work.home.notice = "Session inventory is catching up. Try again after refresh."
	case session.State == "exited":
		work.home.notice = "This session has already exited."
	default:
		work.endPrompt = &endRequest{machine: machine, id: session.ID, label: sessionLabel(session)}
	}
}

func (work *workspace) promptEndConnected(session *connectedSession) {
	if !session.ready.Load() || session.detaching {
		work.home.notice = "Wait for the session to finish connecting or detaching."
		return
	}
	request := session.request
	// Newly created sessions have a name immediately and receive their ID in
	// the inventory. Pin the ID before showing a destructive confirmation.
	for _, machine := range work.home.machines {
		if machine.Name != request.machine {
			continue
		}
		for i := range machine.Sessions {
			summary := &machine.Sessions[i]
			if summary.ID == request.start.Target || request.start.Target == "" && summary.Name == request.start.Name {
				work.promptEnd(machine.Name, summary)
				return
			}
		}
		break
	}
	work.promptEnd(request.machine, nil)
}

func (request *endRequest) confirmation(width, height int) []string {
	if width < 20 {
		return nil
	}
	width -= 2
	lines := []string{"End session?"}
	for _, target := range []string{"Machine: " + request.machine, "Session: " + request.label, "Stops the session's jobs."} {
		// Registry machine and session identifiers are ASCII.
		for len(target) > width {
			lines = append(lines, target[:width])
			target = target[width:]
		}
		lines = append(lines, target)
	}
	lines = append(lines, "y End", "Esc Cancel")
	if len(lines) > height {
		return nil
	}
	return lines
}

func (work *workspace) drawEndPrompt(screen tcell.Screen, width, height int) {
	style := tcell.StyleDefault.Foreground(tcell.ColorYellow).Bold(true)
	lines := work.endPrompt.confirmation(width, height)
	if lines == nil {
		screen.PutStrStyled(0, 0, clipText("Enlarge terminal to confirm · Esc Cancel", width), style)
		return
	}
	for y, line := range lines {
		screen.PutStrStyled(1, y, clipText(line, width-2), style)
	}
}
