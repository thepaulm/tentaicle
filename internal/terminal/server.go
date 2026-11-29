package terminal

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"sync/atomic"
	"syscall"
	"time"
)

var errDisconnected = errors.New("client disconnected terminal")

// Serve starts only the locally configured program after an authenticated
// connection supplies its terminal parameters. No frame selects an executable.
func Serve(ctx context.Context, wire Wire, program Program) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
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
	session, err := Launch(program, start)
	if err != nil {
		send(ctx, wire, frameError, []byte("could not start the configured program"))
		flush(ctx, wire)
		return err
	}
	defer session.Close()
	if err := send(ctx, wire, frameReady, nil); err != nil {
		return err
	}
	outputDone := make(chan error, 1)
	go func() {
		buffer := make([]byte, maxPayload)
		for {
			n, err := session.PTY.Read(buffer)
			if n > 0 {
				if sendErr := send(ctx, wire, frameOutput, buffer[:n]); sendErr != nil {
					outputDone <- sendErr
					return
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, syscall.EIO) {
					err = nil
				}
				outputDone <- err
				return
			}
		}
	}()
	inputDone := make(chan error, 1)
	ack := make(chan struct{}, 1)
	var exiting atomic.Bool
	go func() {
		size := start.Size
		for {
			kind, payload, err := receive(ctx, wire)
			if err != nil {
				inputDone <- err
				return
			}
			switch kind {
			case frameInput:
				if exiting.Load() {
					continue
				}
				_, err = writeAll(session.PTY, payload)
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
					err = errors.New("invalid redraw frame")
					break
				}
				bumped := size
				if bumped.Rows == 65535 {
					bumped.Rows--
				} else {
					bumped.Rows++
				}
				err = session.Resize(bumped)
				if err == nil {
					err = session.Resize(size)
				}
			case frameDisconnect:
				inputDone <- errDisconnected
				return
			case frameExitAck:
				if len(payload) != 0 || !exiting.Load() {
					err = errors.New("unexpected exit acknowledgment")
					break
				}
				ack <- struct{}{}
				return
			default:
				err = errors.New("unexpected client terminal frame")
			}
			if err != nil {
				inputDone <- err
				return
			}
		}
	}()
	waitingOutput := outputDone
	for {
		select {
		case err := <-waitingOutput:
			waitingOutput = nil
			if err != nil {
				return err
			}
		case err := <-inputDone:
			if errors.Is(err, errDisconnected) {
				return nil
			}
			return err
		case <-ctx.Done():
			return ctx.Err()
		case <-session.Done():
			goto finished
		}
	}
finished:
	exiting.Store(true)
	session.Finish()
	if waitingOutput != nil {
		select {
		case err := <-waitingOutput:
			if err != nil {
				return err
			}
		case <-ctx.Done():
			return ctx.Err()
		case err := <-inputDone:
			if errors.Is(err, errDisconnected) {
				return nil
			}
			return err
		}
	}
	code := session.ExitCode()
	exit := make([]byte, 4)
	binary.BigEndian.PutUint32(exit, uint32(code))
	if err := send(ctx, wire, frameExit, exit); err != nil {
		return err
	}
	ackCtx, ackCancel := context.WithTimeout(ctx, 5*time.Second)
	defer ackCancel()
	select {
	case <-ack:
	case <-ackCtx.Done():
		return errors.New("terminal exit acknowledgment not received")
	case err := <-inputDone:
		return err
	}
	if code != 0 {
		return &ExitError{Code: code}
	}
	return nil
}

func writeAll(writer io.Writer, data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n, err := writer.Write(data)
		written += n
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
		data = data[n:]
	}
	return written, nil
}

func flush(ctx context.Context, wire Wire) {
	if drain, ok := wire.(interface{ Drain(context.Context) error }); ok {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		drain.Drain(ctx)
	}
}
