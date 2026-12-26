package tui

import (
	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/probe"
)

// The order puts machines with live terminal activity first.
type machineState int

const (
	connected machineState = iota
	reconnecting
	busy
	online
	unavailable
	offline
)

var machineStates = [...]struct {
	label string
	color tcell.Color
}{
	connected:    {"Connected", tcell.ColorAqua},
	reconnecting: {"Reconnecting", tcell.ColorYellow},
	busy:         {"Busy", tcell.ColorYellow},
	online:       {"Online", tcell.ColorGreen},
	unavailable:  {"Unavailable", tcell.ColorYellow},
	offline:      {"Offline", tcell.ColorGray},
}

func stateOf(machine *probe.MachineSessions) machineState {
	switch {
	case !machine.Online:
		return offline
	case machine.Mode != "terminal" || machine.InventoryUnavailable:
		return unavailable
	}
	state := online
	if machine.Busy {
		state = busy
	}
	for _, session := range machine.Sessions {
		switch session.State {
		case "attached remotely", "attached locally":
			return connected
		case "reconnecting remotely":
			state = reconnecting
		}
	}
	return state
}

func sessionColor(state string) tcell.Color {
	switch state {
	case "attached remotely", "attached locally":
		return machineStates[connected].color
	case "reconnecting remotely":
		return machineStates[reconnecting].color
	case "detached":
		return machineStates[online].color
	default:
		return machineStates[offline].color
	}
}
