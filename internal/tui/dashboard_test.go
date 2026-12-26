package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/probe"
	"github.com/thepaulm/tentaicle/internal/registry"
)

func TestMachineTableAndSessionNavigation(t *testing.T) {
	view := dashboard{loaded: true, machines: []probe.MachineSessions{
		{Machine: registry.Machine{Name: "alpha-offline", LastSeen: time.Now().Add(-2 * time.Hour).Unix()}},
		{
			Machine: registry.Machine{Name: "beta-connected", Mode: "terminal", Online: true},
			Sessions: []registry.SessionSummary{
				{ID: "s1", Name: "work-shell", State: "attached locally"},
				{ID: "s2", Name: "free-shell", State: "detached"},
			},
		},
		{Machine: registry.Machine{Name: "gamma-online", Mode: "terminal", Online: true}},
	}}
	rows := view.rows()
	var names []string
	for _, row := range rows {
		names = append(names, row.machine.Name)
	}
	if !slices.Equal(names, []string{"beta-connected", "gamma-online", "alpha-offline"}) {
		t.Fatalf("unexpected machine rows in state sort: %v", names)
	}

	screen := tcell.NewSimulationScreen("UTF-8")
	if err := screen.Init(); err != nil {
		t.Fatal(err)
	}
	defer screen.Fini()
	screen.SetSize(100, 12)
	view.draw(screen, 100, 12, rows, view.selectRow(rows))
	screen.Show()

	for y, want := range map[int]string{4: "1 attached / 1 detached", 5: "gamma-online", 6: "ago"} {
		cells, width, _ := screen.GetContents()
		var line strings.Builder
		for _, cell := range cells[y*width : (y+1)*width] {
			line.WriteString(string(cell.Runes))
		}
		if !strings.Contains(line.String(), want) {
			t.Errorf("row %d = %q, want %q", y, line.String(), want)
		}
	}
	for y, want := range map[int]tcell.Color{4: tcell.ColorAqua, 5: tcell.ColorGreen, 6: tcell.ColorGray} {
		_, _, style, _ := screen.GetContent(40, y)
		if fg, _, _ := style.Decompose(); fg != want {
			t.Errorf("row %d state color = %v, want %v", y, fg, want)
		}
	}

	refresh := make(chan struct{}, 1)
	view.handleKey(tcell.NewEventKey(tcell.KeyRune, 's', 0), rows, 0, refresh)
	rows = view.rows()
	if selected := view.selectRow(rows); rows[0].machine.Name != "alpha-offline" || selected != 1 {
		t.Fatalf("name sort did not retain selection: first %s, selected %d", rows[0].machine.Name, selected)
	}
	view.handleKey(tcell.NewEventKey(tcell.KeyEnter, 0, 0), rows, 1, refresh)
	sessions := view.rows()
	if len(sessions) != 2 || sessions[0].session == nil || sessions[0].session.Name != "work-shell" {
		t.Fatalf("unexpected session view: %+v", sessions)
	}
	view.handleKey(tcell.NewEventKey(tcell.KeyEscape, 0, 0), sessions, 0, refresh)
	if rows = view.rows(); len(rows) != 3 || view.selectRow(rows) != 1 {
		t.Fatal("returning to the machine list lost the machine selection")
	}
}
