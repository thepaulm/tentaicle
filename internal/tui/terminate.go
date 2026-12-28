package tui

import (
	"context"
	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/registry"
)

type endRequest struct {
	machine string
	id      string
	label   string
	offline *registry.Machine
}

func endKey(key *tcell.EventKey) bool {
	return key.Modifiers() == 0 && (key.Key() == tcell.KeyDelete || key.Key() == tcell.KeyRune && key.Rune() == 'x')
}

func (work *workspace) promptEnd(machine string, session *registry.SessionSummary) {
	switch {
	case work.ending != nil:
		work.home.notice = "Waiting for the previous request to finish."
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

func (work *workspace) promptRemoveMachine(machine registry.Machine) {
	switch {
	case work.ending != nil:
		work.home.notice = "Waiting for the previous request to finish."
	case work.home.stale != nil:
		work.home.notice = "Waiting for a fresh registry inventory."
	case machine.Online:
		work.home.notice = "Only offline machines can be removed here."
	default:
		work.endPrompt = &endRequest{machine: machine.Name, offline: &machine}
	}
}

func (request *endRequest) run(ctx context.Context, client workspaceClient) error {
	if request.offline != nil {
		return client.RemoveOfflineMachine(ctx, *request.offline)
	}
	return client.TerminateSession(ctx, request.machine, request.id)
}

func (request *endRequest) outcome(err error) string {
	if request.offline != nil {
		if err != nil {
			return "Could not confirm removal: " + err.Error()
		}
		return "Removed " + request.machine + " from the registry."
	}
	label := request.machine + " / " + request.label
	if err != nil {
		return "Could not confirm end of " + label + ": " + err.Error()
	}
	return "Ended " + label
}

func (request *endRequest) confirmation(width, height int) []string {
	if width < 20 {
		return nil
	}
	width -= 2
	title, verb := "End session?", "y End"
	details := []string{"Machine: " + request.machine, "Session: " + request.label, "Stops the session's jobs."}
	if request.offline != nil {
		title, verb = "Remove offline machine?", "y Remove"
		details = []string{"Machine: " + request.machine, "This revokes the machine's enrollment.", "If the agent comes back, it must be re-enrolled."}
	}
	var lines []string
	for _, target := range append([]string{title}, details...) {
		// Registry machine and session identifiers are ASCII.
		for len(target) > width {
			lines = append(lines, target[:width])
			target = target[width:]
		}
		lines = append(lines, target)
	}
	lines = append(lines, verb, "Esc Cancel")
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
