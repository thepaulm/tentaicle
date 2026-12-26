package tui

import (
	"context"
	"errors"
	"image/color"
	"sync/atomic"

	"charm.land/cvt"
	uv "github.com/charmbracelet/ultraviolet"
	"github.com/charmbracelet/x/ansi"
	"github.com/gdamore/tcell/v2"
	"github.com/thepaulm/tentaicle/internal/terminal"
)

type connectedSession struct {
	request     openRequest
	emulator    *cvt.SafeEmulator
	buffer      uv.ScreenBuffer
	size        terminal.Size
	input       chan terminal.DisplayInput
	cancel      context.CancelCauseFunc
	done        chan struct{}
	ready       atomic.Bool
	recovering  atomic.Bool
	dirty       atomic.Bool
	statusDirty atomic.Bool
	detaching   bool
}

func newConnectedSession(request openRequest, size terminal.Size) *connectedSession {
	width, height := int(size.Cols), int(size.Rows)
	emulator := cvt.NewSafeEmulator(width, height)
	emulator.SetScrollbackSize(1000)
	// The pane renders text cells, so avoid decoding images that it cannot draw.
	emulator.RegisterApcHandler(func([]byte) bool { return true })
	emulator.RegisterDcsHandler(ansi.Command(0, 0, 'q'), func(ansi.Params, []byte) bool { return true })
	return &connectedSession{
		request: request, emulator: emulator, size: size,
		buffer: uv.NewScreenBuffer(width, height),
		input:  make(chan terminal.DisplayInput, 128),
		done:   make(chan struct{}),
	}
}

func (session *connectedSession) label() string {
	return session.request.machine + " / " + session.request.label
}

func (session *connectedSession) status() string {
	switch {
	case session.detaching:
		return "Detaching"
	case !session.ready.Load():
		return "Connecting"
	case session.recovering.Load():
		return "Reconnecting"
	default:
		return "Connected"
	}
}

func (session *connectedSession) Write(data []byte) (int, error) {
	n, err := session.emulator.Write(data)
	session.dirty.Store(true)
	return n, err
}

func (session *connectedSession) queue(input terminal.DisplayInput) {
	select {
	case <-session.done:
	case session.input <- input:
	default:
		session.cancel(errors.New("terminal input queue is full"))
	}
}

// The virtual terminal sends keys and replies to terminal queries through the
// same pipe. Drain it independently of both rendering and network I/O.
func (session *connectedSession) readInput() {
	var buffer [4096]byte
	for {
		n, err := session.emulator.Read(buffer[:])
		if n > 0 {
			session.queue(terminal.DisplayInput{Bytes: append([]byte(nil), buffer[:n]...)})
		}
		if err != nil {
			return
		}
	}
}

func (session *connectedSession) resize(size terminal.Size) {
	if session.size == size || session.detaching {
		return
	}
	width, height := int(size.Cols), int(size.Rows)
	session.size = size
	session.emulator.Resize(width, height)
	session.buffer.Resize(width, height)
	session.queue(terminal.DisplayInput{Resize: size})
}

func (session *connectedSession) detach() {
	if session.detaching {
		return
	}
	session.detaching = true
	if !session.ready.Load() {
		session.cancel(context.Canceled)
		return
	}
	// A zero-byte pipe write waits until the input reader has queued the
	// preceding keystrokes, without inserting another key into the stream.
	_, _ = session.emulator.InputPipe().Write(nil)
	session.queue(terminal.DisplayInput{Detach: true})
}

func (session *connectedSession) draw(screen tcell.Screen, focused bool) {
	width, height := int(session.size.Cols), int(session.size.Rows)
	session.emulator.Draw(&session.buffer, uv.Rect(0, 0, width, height))
	for y := range height {
		for x := 0; x < width; {
			cell := session.buffer.CellAt(x, y)
			if cell != nil && cell.Width > 0 && x+cell.Width <= width {
				text := cell.Content
				if cell.Style.Attrs&uv.AttrConceal != 0 {
					text = " "
				}
				screen.Put(x, y+1, text, cellStyle(cell.Style))
				x += cell.Width
			} else {
				x++
			}
		}
	}
	if focused && session.emulator.ScrollOffset() == 0 && !session.emulator.CursorHidden() {
		pos := session.emulator.CursorPosition()
		if pos.X >= 0 && pos.X < width && pos.Y >= 0 && pos.Y < height {
			screen.ShowCursor(pos.X, pos.Y+1)
		}
	}
}

func cellStyle(style uv.Style) tcell.Style {
	return tcell.StyleDefault.
		Foreground(cellColor(style.Fg)).
		Background(cellColor(style.Bg)).
		Bold(style.Attrs&uv.AttrBold != 0).
		Dim(style.Attrs&uv.AttrFaint != 0).
		Italic(style.Attrs&uv.AttrItalic != 0).
		Blink(style.Attrs&(uv.AttrBlink|uv.AttrRapidBlink) != 0).
		Reverse(style.Attrs&uv.AttrReverse != 0).
		StrikeThrough(style.Attrs&uv.AttrStrikethrough != 0).
		Underline(style.Underline != uv.UnderlineNone)
}

func cellColor(c color.Color) tcell.Color {
	switch c := c.(type) {
	case nil:
		return tcell.ColorDefault
	case ansi.BasicColor:
		return tcell.PaletteColor(int(c))
	case ansi.IndexedColor:
		return tcell.PaletteColor(int(c))
	default:
		r, g, b, _ := c.RGBA()
		return tcell.NewRGBColor(int32(r>>8), int32(g>>8), int32(b>>8))
	}
}
