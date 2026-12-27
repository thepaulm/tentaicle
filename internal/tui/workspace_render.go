package tui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

func bodyWidth(width int, hasSessions bool) int {
	if hasSessions && width >= 66 {
		return width - min(34, width/3) - 1
	}
	return width
}

func paneSize(width, height int, hasSessions bool) terminal.Size {
	return terminal.Size{
		Cols: uint16(max(1, min(400, bodyWidth(width, hasSessions)))),
		Rows: uint16(max(1, min(150, height-2))),
	}
}

func (work *workspace) draw(screen tcell.Screen) {
	width, height := screen.Size()
	body := bodyWidth(width, len(work.sessions) != 0)
	style := tcell.StyleDefault
	accent := style.Foreground(tcell.ColorTeal).Bold(true)
	screen.Clear()
	screen.HideCursor()
	if work.endPrompt != nil {
		work.drawEndPrompt(screen, width, height)
		screen.Show()
		return
	}
	draw := func(y int, label string, style tcell.Style) {
		if y >= 0 && y < height {
			screen.PutStrStyled(0, y, clipText(safeText(label), body), style)
		}
	}
	if work.focus != nil && body == width {
		work.drawSidebar(screen, 0, width, height)
	} else {
		if active := work.active; active != nil {
			draw(0, " "+active.label()+"  ·  "+active.status(), accent)
			if width >= 20 && height >= 4 {
				active.draw(screen, work.focus == nil && !work.quitPrompt)
			} else {
				draw(1, " Enlarge terminal", style.Dim(true))
			}
			footer := " Ctrl+B: h Home · ↑↓ Switch · s Connected · d Detach"
			if work.home.notice != "" {
				footer = " " + work.home.notice
			}
			draw(height-1, footer, style.Dim(true))
		} else {
			rows := work.home.rows()
			work.home.draw(screen, body, height, rows, work.home.selectRow(rows))
		}
		if body < width {
			work.drawSidebar(screen, body, width-body, height)
		}
	}
	if work.prefix {
		draw(height-1, " Ctrl+B  ↑↓ Switch   h Home   s Connected   d Detach   r Redraw", accent)
	}
	if work.quitPrompt {
		draw(height-2, fmt.Sprintf(" Detach %d session(s) and quit?", len(work.sessions)), accent)
		draw(height-1, " y / Enter Quit   Esc Cancel", accent)
	}
	screen.Show()
}

func (work *workspace) drawSidebar(screen tcell.Screen, x, width, height int) {
	if height < 1 {
		return
	}
	style := tcell.StyleDefault
	accent := style.Foreground(tcell.ColorTeal).Bold(true)
	muted := style.Dim(true)
	showNotice := x == 0 && work.home.notice != ""
	if x > 0 {
		for y := range height {
			screen.PutStrStyled(x, y, "│", muted)
		}
		x++
		width--
	}
	draw := func(y int, label string, style tcell.Style) {
		if y >= 0 && y < height {
			screen.PutStrStyled(x, y, clipText(safeText(label), width), style)
		}
	}
	draw(0, fmt.Sprintf(" CONNECTED (%d)", len(work.sessions)), accent)
	page := max(0, (height-2)/2)
	if work.focus != nil {
		footer := 3
		if showNotice {
			footer++
		}
		page = max(0, (height-footer)/2)
	}
	selected := slices.Index(work.sessions, work.focus)
	if work.focus == nil {
		selected = slices.Index(work.sessions, work.recent)
	}
	work.sidebarTop = max(0, min(work.sidebarTop, len(work.sessions)-page))
	if selected >= 0 && page > 0 {
		work.sidebarTop = min(work.sidebarTop, selected)
		if selected >= work.sidebarTop+page {
			work.sidebarTop = selected - page + 1
		}
	}
	activeStyle := activeSessionStyle(screen.Colors())
	y := 1
	for i := work.sidebarTop; i < min(len(work.sessions), work.sidebarTop+page); i++ {
		session := work.sessions[i]
		marker, itemStyle := "  ", style
		status, statusStyle := session.status(), style.Foreground(tcell.ColorYellow)
		if session == work.active {
			marker, itemStyle = "▸ ", activeStyle
			statusStyle = activeStyle.Bold(true)
			if status == "Connected" {
				status = "Active"
			}
			draw(y, strings.Repeat(" ", width), itemStyle)
			draw(y+1, strings.Repeat(" ", width), itemStyle)
		}
		if session == work.focus {
			if session == work.active {
				itemStyle = itemStyle.Underline(true)
			} else {
				marker, itemStyle = "› ", itemStyle.Reverse(true)
			}
		}
		if status != "Connected" && width > len(status)+6 {
			statusX := width - len(status) - 1
			draw(y, clipText(marker+session.request.machine, statusX-1), itemStyle.Bold(true))
			screen.PutStrStyled(x+statusX, y, status, statusStyle)
		} else {
			draw(y, marker+session.request.machine, itemStyle.Bold(true))
		}
		draw(y+1, "  "+session.request.label, itemStyle)
		y += 2
	}
	if work.focus != nil {
		draw(height-1, " Enter Open · Esc Back", muted)
		draw(height-2, " x End session", muted)
		if showNotice {
			draw(height-3, " "+work.home.notice, style)
		}
	} else {
		draw(height-1, " Ctrl+B s  Select", muted)
	}
}

func activeSessionStyle(colors int) tcell.Style {
	style := tcell.StyleDefault
	switch {
	case colors > 256:
		return style.Foreground(tcell.Color16.TrueColor()).Background(tcell.Color84.TrueColor())
	case colors >= 256:
		// The first 16 palette entries are commonly remapped by terminal themes.
		return style.Foreground(tcell.Color16).Background(tcell.Color84)
	case colors >= 16:
		return style.Foreground(tcell.ColorBlack).Background(tcell.ColorLime)
	default:
		return style.Reverse(true)
	}
}

func clipText(text string, width int) string {
	if width <= 0 {
		return ""
	}
	if uniseg.StringWidth(text) <= width {
		return text
	}
	// Keep a clipped label within its column even with wide graphemes.
	graphemes := uniseg.NewGraphemes(text)
	used, end := 0, 0
	for graphemes.Next() {
		used += graphemes.Width()
		if used >= width {
			break
		}
		_, end = graphemes.Positions()
	}
	return text[:end] + "…"
}
