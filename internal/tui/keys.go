package tui

import (
	"strings"

	uv "github.com/charmbracelet/ultraviolet"
	"github.com/gdamore/tcell/v2"
)

var specialKeys = map[tcell.Key]rune{
	tcell.KeyEnter: uv.KeyEnter, tcell.KeyTab: uv.KeyTab, tcell.KeyBacktab: uv.KeyTab,
	tcell.KeyEscape: uv.KeyEscape, tcell.KeyBackspace: uv.KeyBackspace, tcell.KeyBackspace2: uv.KeyBackspace,
	tcell.KeyUp: uv.KeyUp, tcell.KeyDown: uv.KeyDown, tcell.KeyLeft: uv.KeyLeft, tcell.KeyRight: uv.KeyRight,
	tcell.KeyHome: uv.KeyHome, tcell.KeyEnd: uv.KeyEnd, tcell.KeyPgUp: uv.KeyPgUp, tcell.KeyPgDn: uv.KeyPgDown,
	tcell.KeyInsert: uv.KeyInsert, tcell.KeyDelete: uv.KeyDelete,
	tcell.KeyCtrlLeftSq: '[', tcell.KeyCtrlBackslash: '\\', tcell.KeyCtrlRightSq: ']',
	tcell.KeyCtrlCarat: '^', tcell.KeyCtrlUnderscore: '_', tcell.KeyCtrlSpace: ' ',
}

func virtualKey(event *tcell.EventKey) (uv.KeyPressEvent, bool) {
	var key uv.Key
	for _, modifier := range []struct {
		from tcell.ModMask
		to   uv.KeyMod
	}{
		{tcell.ModShift, uv.ModShift}, {tcell.ModAlt, uv.ModAlt}, {tcell.ModCtrl, uv.ModCtrl}, {tcell.ModMeta, uv.ModMeta},
	} {
		if event.Modifiers()&modifier.from != 0 {
			key.Mod |= modifier.to
		}
	}
	switch k := event.Key(); {
	case k == tcell.KeyRune:
		key.Code = event.Rune()
		if key.Mod&(uv.ModCtrl|uv.ModAlt|uv.ModMeta) == 0 {
			key.Text = string(event.Rune())
		}
	case k >= tcell.KeyCtrlSpace && k <= tcell.KeyCtrlUnderscore:
		key.Mod |= uv.ModCtrl
		if k >= tcell.KeyCtrlA && k <= tcell.KeyCtrlZ {
			key.Code = event.Rune()
		} else {
			key.Code = specialKeys[k]
		}
	case k >= tcell.KeyF1 && k <= tcell.KeyF12:
		key.Code = uv.KeyF1 + rune(k-tcell.KeyF1)
	default:
		key.Code = specialKeys[k]
		if k == tcell.KeyBacktab {
			key.Mod |= uv.ModShift
		}
	}
	return uv.KeyPressEvent(key), key.Code != 0
}

func (session *connectedSession) key(event *tcell.EventKey) {
	if !session.ready.Load() || session.detaching {
		return
	}
	if event.Modifiers() == tcell.ModShift {
		page := max(1, int(session.size.Rows)-1)
		switch event.Key() {
		case tcell.KeyPgUp:
			session.emulator.SetScrollOffset(session.emulator.ScrollOffset() + page)
			return
		case tcell.KeyPgDn:
			session.emulator.SetScrollOffset(session.emulator.ScrollOffset() - page)
			return
		}
	}
	if key, ok := virtualKey(event); ok {
		session.emulator.SetScrollOffset(0)
		session.emulator.SendKey(key)
	}
}

type pastedText struct {
	target *connectedSession
	active bool
	buffer strings.Builder
	full   bool
}

func (paste *pastedText) add(event *tcell.EventKey) {
	if paste.target == nil || paste.full {
		return
	}
	const limit = 64 * 1024
	var text string
	switch event.Key() {
	case tcell.KeyRune:
		text = string(event.Rune())
	case tcell.KeyEnter:
		text = "\r"
	case tcell.KeyTab:
		text = "\t"
	}
	if paste.buffer.Len()+len(text) > limit {
		paste.full = true
		return
	}
	paste.buffer.WriteString(text)
}
