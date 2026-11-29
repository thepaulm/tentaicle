package terminal

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func sizeOf(fd int) (Size, error) {
	cols, rows, err := term.GetSize(fd)
	if err != nil {
		return Size{}, err
	}
	if rows < 1 || cols < 1 || rows > 65535 || cols > 65535 {
		return Size{}, errors.New("invalid local terminal dimensions")
	}
	return Size{Rows: uint16(rows), Cols: uint16(cols)}, nil
}

// Client restores terminal settings after every return, including cancellation,
// a failed start, malformed frames, and a lost network connection.
func Client(ctx context.Context, wire Wire, input, output *os.File) error {
	inFD, outFD := int(input.Fd()), int(output.Fd())
	if !term.IsTerminal(inFD) || !term.IsTerminal(outFD) {
		return errors.New("terminal connections require interactive stdin and stdout")
	}
	size, err := sizeOf(inFD)
	if err != nil {
		return err
	}
	terminalType := os.Getenv("TERM")
	if terminalType == "" {
		terminalType = "xterm-256color"
	}
	start := Start{Size: size, Term: terminalType, Lang: os.Getenv("LANG")}
	payload, err := json.Marshal(start)
	if err != nil {
		return err
	}
	if err := send(ctx, wire, frameStart, payload); err != nil {
		return err
	}
	readyCtx, cancelReady := context.WithTimeout(ctx, 10*time.Second)
	kind, payload, err := receive(readyCtx, wire)
	cancelReady()
	if err != nil {
		return err
	}
	if kind == frameError {
		return fmt.Errorf("remote terminal: %s", payload)
	}
	if kind != frameReady || len(payload) != 0 {
		return errors.New("expected terminal ready frame")
	}
	state, err := term.MakeRaw(inFD)
	if err != nil {
		return err
	}
	defer term.Restore(inFD, state)
	flags, err := unix.FcntlInt(uintptr(outFD), unix.F_GETFL, 0)
	if err != nil {
		return err
	}
	if _, err := unix.FcntlInt(uintptr(outFD), unix.F_SETFL, flags|unix.O_NONBLOCK); err != nil {
		return err
	}
	defer unix.FcntlInt(uintptr(outFD), unix.F_SETFL, flags)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	inputResult := make(chan error, 1)
	inputDone := make(chan struct{})
	go func() { defer close(inputDone); inputResult <- forwardInput(ctx, wire, inFD) }()
	resizes := make(chan os.Signal, 1)
	signal.Notify(resizes, syscall.SIGWINCH)
	defer signal.Stop(resizes)
	resizeDone := make(chan struct{})
	go func() {
		defer close(resizeDone)
		for {
			select {
			case <-ctx.Done():
				return
			case <-resizes:
				if size, err := sizeOf(inFD); err == nil {
					if err := send(ctx, wire, frameResize, encodeSize(size)); err != nil {
						return
					}
				}
			}
		}
	}()
	defer func() { cancel(); <-inputDone; <-resizeDone }()
	// The receive goroutine has a one-frame queue; cancel unblocks its wire read.
	type received struct {
		kind    byte
		payload []byte
		err     error
	}
	frames := make(chan received)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			kind, payload, err := receive(ctx, wire)
			select {
			case frames <- received{kind, payload, err}:
			case <-ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}()
	defer func() { cancel(); <-readDone }()
	var detachDeadline <-chan time.Time
	var detachTimer *time.Timer
	defer func() {
		if detachTimer != nil {
			detachTimer.Stop()
		}
	}()
	for {
		select {
		case <-detachDeadline:
			return errors.New("remote agent did not acknowledge detach")
		case <-ctx.Done():
			return ctx.Err()
		case err := <-inputResult:
			if errors.Is(err, errDisconnected) {
				if sendErr := send(ctx, wire, frameDisconnect, nil); sendErr != nil {
					return sendErr
				}
				detachTimer = time.NewTimer(5 * time.Second)
				detachDeadline = detachTimer.C
				continue
			}
			return err
		case frame := <-frames:
			if frame.err != nil {
				return frame.err
			}
			switch frame.kind {
			case frameDetached:
				if detachTimer == nil || len(frame.payload) != 0 {
					return errors.New("unexpected detach acknowledgment")
				}
				// Confirm receipt before the agent closes signaling, whose loss
				// would otherwise race delivery of the detach acknowledgment.
				if err := send(ctx, wire, frameDetached, nil); err != nil {
					return err
				}
				flush(ctx, wire)
				return nil
			case frameOutput:
				if err := writeTerminal(ctx, outFD, frame.payload); err != nil {
					return err
				}
			case frameExit:
				if len(frame.payload) != 4 {
					return errors.New("invalid terminal exit frame")
				}
				code := int(binary.BigEndian.Uint32(frame.payload))
				if code > 255 {
					return errors.New("invalid remote exit status")
				}
				if err := send(ctx, wire, frameExitAck, nil); err != nil {
					return err
				}
				flush(ctx, wire)
				if code != 0 {
					return &ExitError{Code: code}
				}
				return nil
			case frameError:
				return fmt.Errorf("remote terminal: %s", frame.payload)
			default:
				return errors.New("unexpected agent terminal frame")
			}
		}
	}
}

func forwardInput(ctx context.Context, wire Wire, fd int) error {
	buffer := make([]byte, 4096)
	escape := false
	for {
		if err := poll(ctx, fd, unix.POLLIN); err != nil {
			return err
		}
		n, err := unix.Read(fd, buffer)
		if err == unix.EINTR || err == unix.EAGAIN {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errDisconnected
		}
		data := make([]byte, 0, n+1)
		for _, value := range buffer[:n] {
			if escape {
				escape = false
				switch value {
				case 'd':
					if len(data) != 0 {
						if err := send(ctx, wire, frameInput, data); err != nil {
							return err
						}
					}
					return errDisconnected
				case 'r':
					if len(data) != 0 {
						if err := send(ctx, wire, frameInput, data); err != nil {
							return err
						}
						data = data[:0]
					}
					if err := send(ctx, wire, frameRedraw, nil); err != nil {
						return err
					}
				case 0x02:
					data = append(data, value)
				default:
					data = append(data, 0x02, value)
				}
			} else if value == 0x02 {
				escape = true
			} else {
				data = append(data, value)
			}
		}
		if len(data) != 0 {
			if err := send(ctx, wire, frameInput, data); err != nil {
				return err
			}
		}
	}
}

func poll(ctx context.Context, fd int, events int16) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		fds := []unix.PollFd{{Fd: int32(fd), Events: events}}
		n, err := unix.Poll(fds, 100)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
	}
}

func writeTerminal(ctx context.Context, fd int, data []byte) error {
	for len(data) != 0 {
		if err := poll(ctx, fd, unix.POLLOUT); err != nil {
			return err
		}
		n, err := unix.Write(fd, data)
		if err == unix.EAGAIN || err == unix.EINTR {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return errors.New("terminal output stopped accepting bytes")
		}
		data = data[n:]
	}
	return nil
}
