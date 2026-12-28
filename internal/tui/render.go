package tui

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/probe"
)

func (view *dashboard) draw(screen tcell.Screen, width, height int, rows []row, selected int) {
	base := tcell.StyleDefault
	accent := base.Foreground(tcell.ColorTeal).Bold(true)
	muted := base.Dim(true)
	warning := base.Foreground(tcell.ColorYellow)
	draw := func(y int, label string, style tcell.Style) {
		if y >= 0 && y < height {
			screen.PutStrStyled(0, y, clipText(safeText(label), width), style)
		}
	}
	title := " TENTAICLE  /  REMOTES"
	keys := " ↑↓ Move   Enter Open   n New   s Sort   / Filter   q Quit"
	filter := " /  Search machines and sessions"
	if view.detailMachine != "" {
		title = " REMOTES  /  " + view.detailMachine
		keys = " ↑↓ Move   Enter Attach   x End   n New   Esc Back   / Filter   q Quit"
		filter = " /  Search sessions"
	} else if view.sortByName {
		title += "   ·   Sort: Name"
	} else {
		title += "   ·   Sort: State"
	}
	if view.detailMachine == "" && len(rows) > 0 && !rows[selected].machine.Online {
		keys = " ↑↓ Move   x Remove   s Sort   / Filter   q Quit"
	}
	draw(0, title, accent)
	if height < 7 || width < 20 {
		draw(1, " Enlarge terminal · q to quit", muted)
		return
	}

	if view.search || view.filter != "" {
		filter = " /  " + view.filter
		if view.search {
			filter += "▏"
		}
	}
	draw(2, filter, muted)

	const top = 4
	page := height - top - 2
	view.offset = max(0, min(view.offset, selected, len(rows)-page))
	if selected >= view.offset+page {
		view.offset = selected - page + 1
	}
	view.drawTable(screen, width, rows, selected, top, page)

	if len(rows) == 0 {
		machine := view.detail()
		switch {
		case !view.loaded && view.stale == nil:
			draw(top, " Loading remotes…", muted)
		case !view.loaded:
			draw(top, " Registry inventory unavailable.", muted)
		case view.detailMachine != "" && machine == nil:
			draw(top, " Machine is no longer enrolled.", muted)
		case machine != nil && !machine.Online:
			draw(top, " Machine is offline.", muted)
		case machine != nil && (machine.Mode != "terminal" || machine.InventoryUnavailable):
			draw(top, " Session inventory is unavailable.", muted)
		case view.filter != "":
			draw(top, " No matches.", muted)
		case view.detailMachine != "":
			draw(top, " No sessions. Press n to create one.", muted)
		default:
			draw(top, " No machines enrolled yet.", muted)
		}
	}
	status := view.notice
	if view.stale != nil {
		status = "Registry inventory: " + view.stale.Error()
		if view.loaded {
			status = "Stale · " + status
		}
	}
	if view.search {
		keys = " Enter Done   Esc Clear filter"
	}
	if prompt := view.prompt; prompt != nil {
		if prompt.start.Takeover {
			status = "Take over " + prompt.label + " on " + prompt.machine + "? This detaches the current client."
			keys = " y / Enter Take over   n / Esc Cancel"
		} else {
			status = "New session on " + prompt.machine + " · Name: " + view.name + "▏"
			keys = " Enter Create (name optional)   Esc Cancel"
		}
	}
	if status != "" {
		draw(height-2, " "+status, warning)
	}
	draw(height-1, keys, muted)
}

func (view *dashboard) drawTable(screen tcell.Screen, width int, rows []row, selected, top, page int) {
	base := tcell.StyleDefault
	header := base.Dim(true).Bold(true)
	const nameX = 3
	const stateWidth = 12
	nameWidth := min(64, width*35/100, width-nameX-2-stateWidth)
	if view.detailMachine != "" {
		nameWidth = min(64, max(2, width-25))
	}
	stateX := nameX + nameWidth + 2
	sessionsX := stateX + stateWidth + 2
	lastSeenX := width
	if width >= 72 {
		lastSeenX = width - 15
	}
	put := func(x, y, limit int, text string, style tcell.Style) {
		screen.PutStrStyled(x, y, fmt.Sprintf("%-*.*s", limit, limit, text), style)
	}
	nameHeader := "MACHINE"
	if view.detailMachine != "" {
		nameHeader = "SESSION"
	}
	put(nameX, top-1, nameWidth, nameHeader, header)
	screen.PutStrStyled(stateX, top-1, "STATE", header)
	if view.detailMachine == "" {
		if width >= 48 {
			screen.PutStrStyled(sessionsX, top-1, "SESSIONS", header)
		}
		if lastSeenX < width {
			screen.PutStrStyled(lastSeenX, top-1, "LAST SEEN", header)
		}
	}

	for i := view.offset; i < min(len(rows), view.offset+page); i++ {
		row := rows[i]
		y := top + i - view.offset
		style := base
		if i == selected {
			style = style.Reverse(true)
			screen.PutStrStyled(0, y, " › ", style)
		}
		if row.session != nil {
			put(nameX, y, nameWidth, sessionLabel(row.session), style)
			screen.PutStrStyled(stateX, y, clipText(row.session.State, width-stateX), style.Foreground(sessionColor(row.session.State)))
			continue
		}
		put(nameX, y, nameWidth, row.machine.Name, style.Bold(true))
		state := machineStates[row.state]
		put(stateX, y, stateWidth, state.label, style.Foreground(state.color).Bold(true))
		if width >= 48 {
			summaryWidth := lastSeenX - sessionsX - 2
			put(sessionsX, y, summaryWidth, sessionOverview(row.machine, summaryWidth), style)
		}
		if lastSeenX < width {
			screen.PutStrStyled(lastSeenX, y, lastSeen(row.machine.LastSeen), style)
		}
	}
}

func sessionOverview(machine *probe.MachineSessions, width int) string {
	if !machine.Online || machine.Mode != "terminal" || machine.InventoryUnavailable {
		return "-"
	}
	var attached, detached, reconnecting, exited int
	for _, session := range machine.Sessions {
		switch session.State {
		case "attached remotely", "attached locally":
			attached++
		case "detached":
			detached++
		case "reconnecting remotely":
			reconnecting++
		case "exited":
			exited++
		}
	}
	var labels []string
	for _, group := range []struct {
		count int
		state string
	}{{attached, "attached"}, {reconnecting, "reconnecting"}, {detached, "detached"}, {exited, "exited"}} {
		if group.count > 0 {
			labels = append(labels, fmt.Sprintf("%d %s", group.count, group.state))
		}
	}
	if summary := strings.Join(labels, " / "); summary != "" && len(summary) <= width {
		return summary
	}
	return fmt.Sprint(len(machine.Sessions))
}

func lastSeen(timestamp int64) string {
	if timestamp == 0 {
		return "-"
	}
	age := max(0, time.Since(time.Unix(timestamp, 0))).Truncate(time.Minute)
	switch {
	case age < time.Minute:
		return "Just now"
	case age < time.Hour:
		return fmt.Sprintf("%dm ago", age/time.Minute)
	case age < 24*time.Hour:
		return fmt.Sprintf("%dh %dm ago", age/time.Hour, age%time.Hour/time.Minute)
	default:
		return fmt.Sprintf("%dd ago", age/(24*time.Hour))
	}
}

func safeText(text string) string {
	return strings.Map(func(r rune) rune {
		if !unicode.IsPrint(r) {
			return ' '
		}
		return r
	}, text)
}
