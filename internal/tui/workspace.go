package tui

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"slices"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/probe"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
	"golang.org/x/term"
)

const maxConnections = 16

type sessionResult struct {
	session *connectedSession
	err     error
}

type workspace struct {
	home       dashboard
	sessions   []*connectedSession
	active     *connectedSession
	recent     *connectedSession
	focus      *connectedSession
	sidebarTop int
	prefix     bool
	paste      pastedText
	quitPrompt bool
	endPrompt  *endRequest
	ending     *endRequest
	results    chan sessionResult
}

type workspaceClient interface {
	Inventory(context.Context) ([]probe.MachineSessions, error)
	OpenSession(context.Context, string, terminal.Start, terminal.Display) error
	TerminateSession(context.Context, string, string) error
	RemoveOfflineMachine(context.Context, registry.Machine) error
}

func Run(ctx context.Context, client *probe.DashboardClient) error {
	if !term.IsTerminal(int(os.Stdin.Fd())) || !term.IsTerminal(int(os.Stdout.Fd())) {
		return errors.New("tentaicle-tui requires interactive stdin and stdout")
	}
	screen, err := tcell.NewScreen()
	if err != nil {
		return fmt.Errorf("open workspace screen: %w", err)
	}
	if err := screen.Init(); err != nil {
		return fmt.Errorf("initialize workspace screen: %w", err)
	}
	defer screen.Fini()
	screen.EnablePaste()

	return (&workspace{results: make(chan sessionResult, maxConnections)}).run(ctx, screen, client)
}

func (work *workspace) run(ctx context.Context, screen tcell.Screen, client workspaceClient) error {
	ctx, cancel := context.WithCancel(ctx)
	inventory := make(chan inventoryResult)
	events := make(chan tcell.Event)
	refresh := make(chan struct{}, 1)
	var endResult chan error
	go pollInventory(ctx, client, refresh, inventory)
	go screen.ChannelEvents(events, ctx.Done())
	defer func() {
		cancel()
		if endResult != nil {
			<-endResult
		}
		for range events {
		}
		for range inventory {
		}
		for _, session := range work.sessions {
			<-session.done
		}
	}()

	frames := time.NewTicker(time.Second / 30)
	defer frames.Stop()
	var redrawUntil time.Time
	work.draw(screen)
	for {
		redraw := true
		select {
		case <-ctx.Done():
			return ctx.Err()
		case result, ok := <-inventory:
			if !ok {
				return ctx.Err()
			}
			work.home.stale = result.err
			if result.err == nil {
				work.home.machines, work.home.loaded = result.machines, true
			}
		case err := <-endResult:
			target := work.ending
			work.ending, endResult = nil, nil
			work.home.notice = target.outcome(err)
			requestRefresh(refresh)
		case result := <-work.results:
			work.remove(result)
			requestRefresh(refresh)
		case now := <-frames.C:
			redraw = false
			for _, session := range work.sessions {
				if session.statusDirty.Swap(false) {
					redraw = true
				}
				if session.dirty.Swap(false) && session == work.active {
					redraw = true
					// Synchronized terminal output can become visible without another write.
					redrawUntil = now.Add(time.Second)
				}
			}
			redraw = redraw || now.Before(redrawUntil)
		case event, ok := <-events:
			if !ok {
				return ctx.Err()
			}
			switch event := event.(type) {
			case *tcell.EventError:
				return fmt.Errorf("workspace terminal: %w", event)
			case *tcell.EventResize:
				width, height := screen.Size()
				size := paneSize(width, height, len(work.sessions) > 0)
				for _, session := range work.sessions {
					session.resize(size)
				}
			case *tcell.EventPaste:
				work.handlePaste(event)
			case *tcell.EventKey:
				if work.paste.active {
					work.paste.add(event)
					continue
				}
				if target := work.endPrompt; target != nil {
					switch {
					case event.Key() == tcell.KeyEscape || event.Key() == tcell.KeyRune && event.Rune() == 'n':
						work.endPrompt = nil
					case event.Key() == tcell.KeyRune && event.Rune() == 'y' && event.Modifiers() == 0:
						width, height := screen.Size()
						if target.confirmation(width, height) != nil {
							work.ending, work.endPrompt = target, nil
							if target.offline != nil {
								work.home.notice = "Removing " + target.machine + "…"
							} else {
								work.home.notice = "Ending " + target.machine + " / " + target.label + "…"
							}
							result := make(chan error, 1)
							endResult = result
							go func() {
								result <- target.run(ctx, client)
							}()
						}
					}
					work.draw(screen)
					continue
				}
				request, quit := work.handleKey(event, refresh)
				if quit {
					work.detachAll(ctx)
					return nil
				}
				if request != nil {
					width, height := screen.Size()
					work.connect(ctx, client, request, paneSize(width, height, true))
				}
			}
		}
		if redraw {
			work.draw(screen)
		}
	}
}

func requestRefresh(refresh chan<- struct{}) {
	select {
	case refresh <- struct{}{}:
	default:
	}
}

func (work *workspace) connect(ctx context.Context, client workspaceClient, request *openRequest, size terminal.Size) {
	if len(work.sessions) == maxConnections {
		work.home.notice = fmt.Sprintf("Detach a session to open another (limit %d).", maxConnections)
		return
	}
	if request.start.Action == "new" {
		if request.start.Name == "" {
			request.start.Name = "shell-" + rand.Text()[:8]
		}
		request.label = request.start.Name
	}
	session := newConnectedSession(*request, size)
	sessionCtx, cancel := context.WithCancelCause(ctx)
	session.cancel = cancel
	work.sessions = append(work.sessions, session)
	work.show(session)
	work.home.notice = ""
	go func() {
		defer close(session.done)
		defer cancel(nil)
		inputDone := make(chan struct{})
		go func() {
			defer close(inputDone)
			session.readInput()
		}()
		err := client.OpenSession(sessionCtx, request.machine, request.start, terminal.Display{
			Size: size, Input: session.input, Output: session,
			Ready: func() {
				session.ready.Store(true)
				session.statusDirty.Store(true)
			},
			Recovering: func(recovering bool) {
				session.recovering.Store(recovering)
				session.statusDirty.Store(true)
			},
		})
		_ = session.emulator.Close()
		<-inputDone
		if cause := context.Cause(sessionCtx); cause != nil && !errors.Is(cause, context.Canceled) {
			err = cause
		}
		select {
		case work.results <- sessionResult{session, err}:
		case <-ctx.Done():
		}
	}()
}

func (work *workspace) remove(result sessionResult) {
	session := result.session
	i := slices.Index(work.sessions, session)
	if i < 0 {
		return
	}
	work.sessions = slices.Delete(work.sessions, i, i+1)
	if work.recent == session {
		work.recent = nil
	}
	if work.focus == session {
		work.focus = nil
	}
	if work.active == session {
		work.active, work.focus = nil, nil
	}
	switch {
	case result.err != nil && !errors.Is(result.err, context.Canceled):
		var exit *terminal.ExitError
		if errors.As(result.err, &exit) {
			work.home.notice = fmt.Sprintf("%s exited with status %d.", session.label(), exit.Code)
		} else {
			work.home.notice = session.label() + ": " + result.err.Error()
		}
	case session.detaching:
		work.home.notice = "Detached from " + session.label()
	default:
		work.home.notice = session.label() + " exited."
	}
}

func (work *workspace) detachAll(ctx context.Context) {
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for _, session := range work.sessions {
		session.detach()
	}
	for _, session := range work.sessions {
		select {
		case <-session.done:
		case <-wait.Done():
			return
		}
	}
}

func (work *workspace) show(session *connectedSession) {
	work.active, work.recent, work.focus = session, session, nil
	session.dirty.Store(true)
}

func (work *workspace) goHome() {
	work.active, work.focus = nil, nil
	work.home.prompt, work.home.search = nil, false
	if work.home.detailMachine != "" {
		work.home.selected = selection{machine: work.home.detailMachine}
		work.home.filter, work.home.detailMachine = work.home.machineFilter, ""
		work.home.offset = 0
	}
}

func (work *workspace) switchSession(from *connectedSession, step int) *connectedSession {
	i := slices.Index(work.sessions, from)
	if i < 0 && step < 0 {
		i = 0
	}
	count := len(work.sessions)
	for range count {
		i = (i + step + count) % count
		if session := work.sessions[i]; !session.detaching {
			return session
		}
	}
	return nil
}

func (work *workspace) existing(row row) *connectedSession {
	if row.session == nil {
		return nil
	}
	for _, session := range work.sessions {
		request := session.request
		if row.machine.Name == request.machine &&
			(row.session.ID == request.start.Target || row.session.Name != "" && row.session.Name == request.start.Name) {
			return session
		}
	}
	return nil
}

func (work *workspace) handlePaste(event *tcell.EventPaste) {
	if event.Start() {
		work.prefix = false
		work.paste = pastedText{active: true}
		if work.endPrompt == nil && work.focus == nil && work.active != nil && work.active.ready.Load() && !work.active.detaching {
			work.paste.target = work.active
		}
		return
	}
	if paste := &work.paste; paste.target != nil && paste.target == work.active && !paste.target.detaching {
		if paste.full {
			work.home.notice = "Paste exceeds the 64 KiB limit."
		} else {
			paste.target.emulator.Paste(paste.buffer.String())
		}
	}
	work.paste = pastedText{}
}

func (work *workspace) handleKey(key *tcell.EventKey, refresh chan<- struct{}) (*openRequest, bool) {
	if work.quitPrompt {
		switch {
		case key.Key() == tcell.KeyEscape || key.Rune() == 'n':
			work.quitPrompt = false
		case key.Key() == tcell.KeyEnter || key.Rune() == 'y':
			return nil, true
		}
		return nil, false
	}
	if work.prefix {
		work.prefix = false
		work.shortcut(key)
		return nil, false
	}
	if key.Key() == tcell.KeyCtrlB {
		work.prefix = true
		return nil, false
	}
	if work.focus != nil {
		if endKey(key) {
			work.promptEndConnected(work.focus)
			requestRefresh(refresh)
			return nil, false
		}
		switch key.Key() {
		case tcell.KeyUp:
			work.focus = work.switchSession(work.focus, -1)
		case tcell.KeyDown:
			work.focus = work.switchSession(work.focus, 1)
		case tcell.KeyEnter:
			work.show(work.focus)
		case tcell.KeyEscape:
			work.focus = nil
		}
		return nil, false
	}
	if work.active != nil {
		work.active.key(key)
		return nil, false
	}
	if key.Key() == tcell.KeyCtrlC {
		work.quitPrompt = len(work.sessions) > 0
		return nil, !work.quitPrompt
	}
	rows := work.home.rows()
	selected := work.home.selectRow(rows)
	if endKey(key) && work.home.prompt == nil && !work.home.search && len(rows) != 0 {
		row := rows[selected]
		if row.session != nil {
			work.promptEnd(row.machine.Name, row.session)
		} else {
			work.promptRemoveMachine(row.machine.Machine)
		}
		return nil, false
	}
	if key.Key() == tcell.KeyEnter && work.home.prompt == nil && !work.home.search && len(rows) != 0 {
		if session := work.existing(rows[selected]); session != nil {
			if session.detaching {
				work.home.notice = "Session is still detaching."
			} else {
				work.show(session)
			}
			return nil, false
		}
	}
	request, done := work.home.handleKey(key, rows, selected, refresh)
	if done && request == nil && len(work.sessions) != 0 {
		work.quitPrompt = true
		return nil, false
	}
	return request, done && request == nil
}

func (work *workspace) shortcut(key *tcell.EventKey) {
	switch {
	case key.Key() == tcell.KeyUp || key.Key() == tcell.KeyDown:
		step := 1
		if key.Key() == tcell.KeyUp {
			step = -1
		}
		if session := work.switchSession(work.recent, step); session != nil {
			work.show(session)
		}
	case key.Rune() == 'h' && key.Key() == tcell.KeyRune && key.Modifiers() == 0:
		work.goHome()
	case key.Rune() == 's' && key.Key() == tcell.KeyRune && key.Modifiers() == 0:
		work.focus = work.recent
		if work.focus == nil || work.focus.detaching {
			work.focus = work.switchSession(nil, 1)
		}
	case key.Rune() == 'd' && key.Key() == tcell.KeyRune && key.Modifiers() == 0 && work.active != nil:
		work.active.detach()
		work.goHome()
	case key.Rune() == 'r' && key.Key() == tcell.KeyRune && key.Modifiers() == 0 && work.active != nil:
		work.active.queue(terminal.DisplayInput{Redraw: true})
	case key.Key() == tcell.KeyEscape:
	default:
		if work.active != nil && work.focus == nil {
			work.active.key(tcell.NewEventKey(tcell.KeyCtrlB, 'b', tcell.ModCtrl))
			if key.Key() != tcell.KeyCtrlB {
				work.active.key(key)
			}
		}
	}
}
