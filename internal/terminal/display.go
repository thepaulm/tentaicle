package terminal

import (
	"context"
	"errors"
	"io"
)

// DisplayInput carries terminal input and local controls in delivery order.
type DisplayInput struct {
	Bytes  []byte
	Resize Size
	Redraw bool
	Detach bool
}

// Display connects a terminal session to an embedded terminal emulator.
type Display struct {
	Size       Size
	Input      <-chan DisplayInput
	Output     io.Writer
	Ready      func()
	Recovering func(bool)
}

// RunDisplay uses the same terminal framing, detach handshake, and replay
// accounting as ClientSession. The display owns its input and output streams.
func RunDisplay(ctx context.Context, conn RemoteConnection, dial Reconnect, start Start, display Display) error {
	run := func(wire Wire, start Start) error {
		start.Size = display.Size
		start.Term = "xterm-256color"
		if err := startClient(ctx, wire, start); err != nil {
			return err
		}
		if display.Ready != nil {
			display.Ready()
		}
		return runClient(ctx, wire, func(ctx context.Context) error {
			return forwardDisplayInput(ctx, wire, display.Input)
		}, func(_ context.Context, data []byte) error {
			n, err := display.Output.Write(data)
			if err == nil && n != len(data) {
				err = io.ErrShortWrite
			}
			return err
		})
	}
	if dial != nil {
		return withReconnect(conn, dial, start, display.Recovering, run)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(conn.Context, cancel)
	defer stop()
	err := run(conn.Wire, start)
	if errors.Is(err, context.Canceled) && conn.Context.Err() != nil {
		return context.Cause(conn.Context)
	}
	return err
}

func forwardDisplayInput(ctx context.Context, wire Wire, input <-chan DisplayInput) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case event, ok := <-input:
			if !ok || event.Detach {
				return errDisconnected
			}
			var err error
			switch {
			case event.Redraw:
				err = send(ctx, wire, frameRedraw, nil)
			case event.Resize != (Size{}):
				err = send(ctx, wire, frameResize, encodeSize(event.Resize))
			case len(event.Bytes) != 0:
				err = sendClientInput(ctx, wire, event.Bytes)
			}
			if err != nil {
				return err
			}
		}
	}
}
