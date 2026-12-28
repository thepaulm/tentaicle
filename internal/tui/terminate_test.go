package tui

import (
	"testing"

	"github.com/gdamore/tcell/v2"

	"github.com/thepaulm/tentaicle/internal/probe"
	"github.com/thepaulm/tentaicle/internal/registry"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

func TestEndConnectedPinsSessionID(t *testing.T) {
	work := workspace{home: dashboard{machines: []probe.MachineSessions{{
		Machine:  registry.Machine{Name: "office"},
		Sessions: []registry.SessionSummary{{ID: "s-one", Name: "work", State: "attached remotely"}},
	}}}}
	session := &connectedSession{request: openRequest{
		machine: "office",
		start:   terminal.Start{Action: "new", Name: "work"},
	}}
	work.promptEndConnected(session)
	if work.endPrompt != nil {
		t.Fatal("a still-connecting session should not be a termination target")
	}
	session.ready.Store(true)
	work.promptEndConnected(session)
	if got := work.endPrompt; got == nil || *got != (endRequest{machine: "office", id: "s-one", label: "work"}) {
		t.Fatalf("incorrect target: %+v", got)
	}
	work.home.machines[0].Sessions[0].ID = "s-two"
	if work.endPrompt.id != "s-one" {
		t.Fatal("refresh changed the confirmed session ID")
	}
}

func TestRemoveMachineOnlyPromptsForOfflineSelection(t *testing.T) {
	work := workspace{home: dashboard{machines: []probe.MachineSessions{
		{Machine: registry.Machine{ID: "a", Name: "active", Online: true, Mode: "terminal"}},
		{Machine: registry.Machine{ID: "b", Name: "old", LastSeen: 1}},
	}}}
	del := tcell.NewEventKey(tcell.KeyDelete, 0, 0)
	refresh := make(chan struct{}, 1)
	work.handleKey(del, refresh)
	if work.endPrompt != nil {
		t.Fatal("online machine offered removal")
	}
	work.handleKey(tcell.NewEventKey(tcell.KeyDown, 0, 0), refresh)
	work.handleKey(del, refresh)
	if p := work.endPrompt; p == nil || p.offline == nil || p.offline.ID != "b" {
		t.Fatalf("incorrect offline selection: %+v", p)
	}
}
