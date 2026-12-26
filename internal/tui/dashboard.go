// Package tui presents the remote inventory and hands the screen to the
// existing terminal client for interactive sessions.
package tui

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/probe"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
	"golang.org/x/term"
)

type selection struct{ machine, session string }

type row struct {
	selection
	machine *probe.MachineSessions
	session *registry.SessionSummary
	state   machineState
}

type inventoryResult struct {
	machines []probe.MachineSessions
	err      error
}

type openRequest struct {
	machine string
	label   string
	start   terminal.Start
}

type dashboard struct {
	machines      []probe.MachineSessions
	loaded        bool
	stale         error
	notice        string
	selected      selection
	offset        int
	filter        string
	machineFilter string
	detailMachine string
	sortByName    bool
	search        bool
	prompt        *openRequest
	name          string
}

func Run(ctx context.Context, client *probe.DashboardClient) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("tentaicle-tui requires interactive stdin and stdout")
	}
	var view dashboard
	for ctx.Err() == nil {
		screen, err := tcell.NewScreen()
		if err != nil {
			return fmt.Errorf("open dashboard screen: %w", err)
		}
		if err := screen.Init(); err != nil {
			return fmt.Errorf("initialize dashboard screen: %w", err)
		}
		request, err := view.browse(ctx, screen, client)
		if request == nil || err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "Connecting to %s…\n", request.machine)
		view.notice = ""
		if err := client.OpenSession(ctx, request.machine, request.start); err != nil {
			view.notice = err.Error()
		} else {
			view.notice = "Returned from " + request.machine
		}
		// An attachment may have changed the inventory while the dashboard was closed.
		view.stale = errors.New("refreshing after terminal session")
	}
	return ctx.Err()
}

func (view *dashboard) browse(ctx context.Context, screen tcell.Screen, client *probe.DashboardClient) (*openRequest, error) {
	defer screen.Fini()
	ctx, cancel := context.WithCancel(ctx)
	results := make(chan inventoryResult)
	events := make(chan tcell.Event)
	refresh := make(chan struct{}, 1)
	go pollInventory(ctx, client, refresh, results)
	go screen.ChannelEvents(events, ctx.Done())
	defer func() {
		cancel()
		for range events {
		}
		for range results {
		}
	}()

	for {
		rows := view.rows()
		selected := view.selectRow(rows)
		view.render(screen, rows, selected)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case result, ok := <-results:
			if !ok {
				return nil, ctx.Err()
			}
			view.stale = result.err
			if result.err == nil {
				view.machines, view.loaded = result.machines, true
			}
		case event, ok := <-events:
			if !ok {
				return nil, ctx.Err()
			}
			switch event := event.(type) {
			case *tcell.EventError:
				return nil, fmt.Errorf("dashboard terminal: %s", event.Error())
			case *tcell.EventResize:
				screen.Sync()
			case *tcell.EventKey:
				if event.Key() == tcell.KeyCtrlC {
					return nil, nil
				}
				request, done := view.handleKey(event, rows, selected, refresh)
				if done {
					return request, nil
				}
			}
		}
	}
}

func pollInventory(ctx context.Context, client *probe.DashboardClient, refresh <-chan struct{}, results chan<- inventoryResult) {
	defer close(results)
	for ctx.Err() == nil {
		machines, err := client.Inventory(ctx)
		select {
		case results <- inventoryResult{machines, err}:
		case <-ctx.Done():
			return
		}
		timer := time.NewTimer(3 * time.Second)
		select {
		case <-timer.C:
		case <-refresh:
		case <-ctx.Done():
		}
		timer.Stop()
	}
}

func (view *dashboard) rows() []row {
	query := strings.ToLower(view.filter)
	var rows []row
	if view.detailMachine != "" {
		if machine := view.detail(); machine != nil {
			for i := range machine.Sessions {
				session := &machine.Sessions[i]
				if strings.Contains(strings.ToLower(sessionLabel(session)), query) {
					rows = append(rows, row{selection: selection{machine.Name, session.ID}, machine: machine, session: session})
				}
			}
		}
		return rows
	}

	for i := range view.machines {
		machine := &view.machines[i]
		if strings.Contains(strings.ToLower(machine.Name), query) || slices.ContainsFunc(machine.Sessions, func(session registry.SessionSummary) bool {
			return strings.Contains(strings.ToLower(sessionLabel(&session)), query)
		}) {
			rows = append(rows, row{selection: selection{machine: machine.Name}, machine: machine, state: stateOf(machine)})
		}
	}
	slices.SortFunc(rows, func(a, b row) int {
		if !view.sortByName && a.state != b.state {
			return cmp.Compare(a.state, b.state)
		}
		return cmp.Compare(a.machine.Name, b.machine.Name)
	})
	return rows
}

func (view *dashboard) detail() *probe.MachineSessions {
	i := slices.IndexFunc(view.machines, func(machine probe.MachineSessions) bool {
		return machine.Name == view.detailMachine
	})
	if i < 0 {
		return nil
	}
	return &view.machines[i]
}

func (view *dashboard) selectRow(rows []row) int {
	for i, row := range rows {
		if row.selection == view.selected {
			return i
		}
	}
	if len(rows) > 0 {
		view.selected = rows[0].selection
	}
	return 0
}

func (view *dashboard) handleKey(key *tcell.EventKey, rows []row, selected int, refresh chan<- struct{}) (*openRequest, bool) {
	if view.prompt != nil {
		return view.handlePrompt(key)
	}
	if view.search {
		switch key.Key() {
		case tcell.KeyEnter:
			view.search = false
		case tcell.KeyEscape:
			view.search, view.filter = false, ""
		default:
			view.filter = editText(view.filter, key)
		}
		return nil, false
	}
	switch key.Key() {
	case tcell.KeyUp, tcell.KeyDown:
		if len(rows) > 0 {
			step := 1
			if key.Key() == tcell.KeyUp {
				step = -1
			}
			view.selected = rows[max(0, min(len(rows)-1, selected+step))].selection
		}
	case tcell.KeyEscape:
		if view.detailMachine != "" {
			view.selected = selection{machine: view.detailMachine}
			view.filter, view.detailMachine, view.offset = view.machineFilter, "", 0
			view.notice = ""
		} else {
			view.filter = ""
		}
	case tcell.KeyEnter:
		if len(rows) > 0 {
			current := rows[selected]
			if current.session == nil && len(current.machine.Sessions) > 0 {
				view.detailMachine, view.machineFilter = current.machine.Name, view.filter
				if strings.Contains(strings.ToLower(current.machine.Name), strings.ToLower(view.filter)) {
					view.filter = ""
				}
				view.offset, view.notice = 0, ""
			} else {
				return view.open(current, current.session == nil)
			}
		}
	case tcell.KeyRune:
		switch key.Rune() {
		case 'q':
			return nil, true
		case '/':
			view.search = true
		case 'r':
			select {
			case refresh <- struct{}{}:
			default:
			}
		case 's':
			if view.detailMachine == "" {
				view.sortByName = !view.sortByName
			}
		case 'n':
			if len(rows) > 0 {
				return view.open(rows[selected], true)
			}
			if machine := view.detail(); machine != nil {
				return view.open(row{machine: machine}, true)
			}
		}
	}
	return nil, false
}

func (view *dashboard) open(row row, create bool) (*openRequest, bool) {
	view.notice = ""
	switch {
	case view.stale != nil:
		view.notice = "Waiting for a fresh registry inventory."
	case !row.machine.Online:
		view.notice = row.machine.Name + " is offline."
	case row.machine.Mode != "terminal":
		view.notice = row.machine.Name + " does not offer terminal sessions."
	case row.machine.InventoryUnavailable:
		view.notice = "Session inventory is unavailable on " + row.machine.Name + "."
	case create:
		view.name = ""
		view.prompt = &openRequest{machine: row.machine.Name, start: terminal.Start{Action: "new"}}
	case row.session.State == "exited":
		view.notice = "This session has exited. Press n to start a new one."
	default:
		request := &openRequest{machine: row.machine.Name, label: sessionLabel(row.session), start: terminal.Start{Action: "attach", Target: row.session.ID}}
		if row.session.State == "detached" {
			return request, true
		}
		request.start.Takeover = true
		view.prompt = request
	}
	return nil, false
}

func (view *dashboard) handlePrompt(key *tcell.EventKey) (*openRequest, bool) {
	request := view.prompt
	switch {
	case key.Key() == tcell.KeyEscape:
		view.prompt = nil
	case key.Key() == tcell.KeyEnter || request.start.Takeover && key.Rune() == 'y':
		// The target stays fixed while the prompt is open. The coordinator and
		// agent still check presence, authorization and attachment at connect time.
		view.prompt = nil
		if view.stale != nil {
			view.notice = "Waiting for a fresh registry inventory."
			break
		}
		if request.start.Action == "new" {
			request.start.Name = view.name
		}
		return request, true
	case request.start.Takeover && key.Rune() == 'n':
		view.prompt = nil
	case !request.start.Takeover:
		view.name = editText(view.name, key)
	}
	return nil, false
}

func editText(value string, key *tcell.EventKey) string {
	switch key.Key() {
	case tcell.KeyBackspace, tcell.KeyBackspace2:
		runes := []rune(value)
		if len(runes) > 0 {
			return string(runes[:len(runes)-1])
		}
	case tcell.KeyRune:
		if len(value) < 64 && unicode.IsPrint(key.Rune()) {
			return value + string(key.Rune())
		}
	}
	return value
}

func sessionLabel(s *registry.SessionSummary) string {
	if s.Name == "" {
		return s.ID
	}
	return s.Name
}
