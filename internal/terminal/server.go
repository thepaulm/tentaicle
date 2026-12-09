package terminal

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

var errDisconnected = errors.New("client disconnected terminal")

// Serve serves a single connection and cleans up afterward. Persistent agents
// keep a Host for their full lifetime and call Host.Attach for each connection.
func Serve(ctx context.Context, wire Wire, program Program) error {
	host := NewHost(ctx, program)
	defer host.Close()
	return host.Attach(ctx, wire)
}

func (host *Host) Attach(ctx context.Context, wire Wire) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopHost := context.AfterFunc(host.ctx, cancel)
	defer stopHost()
	startCtx, done := context.WithTimeout(ctx, 10*time.Second)
	kind, payload, err := receive(startCtx, wire)
	done()
	if err != nil {
		return err
	}
	if kind != frameStart {
		return errors.New("first terminal frame must be start")
	}
	var start Start
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&start); err != nil {
		return errors.New("invalid terminal start frame")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return errors.New("invalid terminal start frame")
	}
	if err := validateStart(start); err != nil {
		return err
	}
	run, sub, replay, truncated, err := host.subscribe(start)
	if err != nil {
		send(ctx, wire, frameError, []byte("could not attach the configured program"))
		flush(ctx, wire)
		return err
	}
	var workers sync.WaitGroup
	defer func() {
		cancel()
		sub.cancel()
		workers.Wait()
		host.unsubscribe(run, sub)
	}()
	if err := redraw(run.session, start.Size); err != nil {
		select {
		case <-run.session.Done():
		default:
			return err
		}
	}
	if err := send(ctx, wire, frameReady, nil); err != nil {
		return err
	}
	inputDone, outputDone := make(chan error, 1), make(chan error, 1)
	ack := make(chan struct{}, 1)
	var exiting atomic.Bool
	workers.Add(2)
	go func() {
		defer workers.Done()
		inputDone <- readAttachment(ctx, wire, run.session, start.Size, &exiting, ack)
	}()
	go func() {
		defer workers.Done()
		outputDone <- writeAttachment(ctx, wire, run, sub, replay, truncated, &exiting, ack)
	}()
	select {
	case err := <-inputDone:
		if errors.Is(err, errDisconnected) {
			// Stop output before acknowledging detach. All preceding input
			// frames have already been written to the PTY in receive order.
			cancel()
			sub.cancel()
			workers.Wait()
			ackCtx, ackCancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer ackCancel()
			if err := send(ackCtx, wire, frameDetached, nil); err != nil {
				return err
			}
			flush(ackCtx, wire)
			kind, payload, err := receive(ackCtx, wire)
			if err != nil {
				return err
			}
			if kind != frameDetached || len(payload) != 0 {
				return errors.New("expected detach receipt acknowledgment")
			}
			return nil
		}
		return err
	case err := <-outputDone:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func readAttachment(ctx context.Context, wire Wire, session *Session, size Size, exiting *atomic.Bool, ack chan<- struct{}) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		kind, payload, err := receive(ctx, wire)
		if err != nil {
			return err
		}
		switch kind {
		case frameInput:
			if exiting.Load() {
				continue
			}
			err = writePTY(ctx, session, payload)
			if errors.Is(err, syscall.EIO) {
				err = nil
			}
		case frameResize:
			if exiting.Load() {
				continue
			}
			size, err = decodeSize(payload)
			if err == nil {
				err = session.Resize(size)
			}
			if errors.Is(err, syscall.EIO) {
				err = nil
			}
		case frameRedraw:
			if exiting.Load() {
				continue
			}
			if len(payload) != 0 {
				return errors.New("invalid redraw frame")
			}
			err = redraw(session, size)
		case frameDisconnect:
			if len(payload) != 0 {
				return errors.New("invalid detach frame")
			}
			return errDisconnected
		case frameExitAck:
			if len(payload) != 0 || !exiting.Load() {
				return errors.New("unexpected exit acknowledgment")
			}
			ack <- struct{}{}
			// Keep receiving until the output worker consumes the acknowledgment;
			// returning nil here could race it and drop a nonzero exit status.
			<-ctx.Done()
			return ctx.Err()
		default:
			return errors.New("unexpected client terminal frame")
		}
		if err != nil {
			return err
		}
	}
}

func writeAttachment(ctx context.Context, wire Wire, run *runningProgram, sub *subscriber, replay []byte, truncated bool, exiting *atomic.Bool, ack <-chan struct{}) error {
	if replay != nil {
		// Replayed cursor coordinates are relative to a clean screen.
		if err := send(ctx, wire, frameOutput, []byte("\x1b[0m\x1b[H\x1b[2J")); err != nil {
			return err
		}
	}
	if truncated {
		if err := send(ctx, wire, frameOutput, []byte("\r\n[tentaicle: earlier output discarded]\r\n")); err != nil {
			return err
		}
	}
	for len(replay) > 0 {
		n := min(len(replay), maxPayload)
		if err := send(ctx, wire, frameOutput, replay[:n]); err != nil {
			return err
		}
		replay = replay[n:]
	}
	for {
		select {
		case chunk := <-sub.output:
			if err := send(ctx, wire, frameOutput, chunk); err != nil {
				return err
			}
		case <-run.done:
			// The pump has completed every publish before closing done.
			for {
				select {
				case chunk := <-sub.output:
					if err := send(ctx, wire, frameOutput, chunk); err != nil {
						return err
					}
				default:
					goto finished
				}
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
finished:
	exiting.Store(true)
	data := make([]byte, 4)
	binary.BigEndian.PutUint32(data, uint32(run.code))
	if err := send(ctx, wire, frameExit, data); err != nil {
		return err
	}
	ackCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	select {
	case <-ack:
	case <-ackCtx.Done():
		return errors.New("terminal exit acknowledgment not received")
	}
	if run.code != 0 {
		return &ExitError{Code: run.code}
	}
	return nil
}

func redraw(session *Session, size Size) error {
	bumped := size
	if bumped.Rows == 65535 {
		bumped.Rows--
	} else {
		bumped.Rows++
	}
	if err := session.Resize(bumped); err != nil {
		return err
	}
	return session.Resize(size)
}

func writePTY(ctx context.Context, session *Session, data []byte) error {
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := session.PTY.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return err
		}
		n, err := session.PTY.Write(data)
		data = data[n:]
		if errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

func flush(ctx context.Context, wire Wire) {
	if drain, ok := wire.(interface{ Drain(context.Context) error }); ok {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		drain.Drain(ctx)
	}
}
