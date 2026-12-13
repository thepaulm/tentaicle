// Package terminal manages PTYs and terminal frames independently of WebRTC and
// coordinator authorization. Call Serve or Host.Attach only after authenticating
// the connection.
package terminal

import (
	"context"
	"encoding/binary"
	"errors"
)

const frameVersion = 1

const (
	frameStart byte = iota + 1
	frameInput
	frameOutput
	frameResize
	frameReady
	frameExit
	frameError
	frameDisconnect
	frameExitAck
	frameRedraw
	frameDetached
	frameSessions
	frameSequencedInput
	frameInputAck
	frameOffsetOutput
	frameExecStderr
	frameInputClose
)

const maxFrameSize = 16 * 1024
const maxPayload = maxFrameSize - 2

type Wire interface {
	Send(context.Context, []byte) error
	Receive(context.Context) ([]byte, error)
}

func send(ctx context.Context, wire Wire, kind byte, payload []byte) error {
	if len(payload) > maxPayload {
		return errors.New("terminal payload exceeds frame limit")
	}
	data := make([]byte, 2+len(payload))
	data[0], data[1] = frameVersion, kind
	copy(data[2:], payload)
	return wire.Send(ctx, data)
}

func receive(ctx context.Context, wire Wire) (byte, []byte, error) {
	data, err := wire.Receive(ctx)
	if err != nil {
		return 0, nil, err
	}
	if len(data) < 2 || len(data) > maxFrameSize || data[0] != frameVersion {
		return 0, nil, errors.New("invalid terminal protocol frame")
	}
	return data[1], data[2:], nil
}

type Size struct {
	Rows uint16 `json:"rows"`
	Cols uint16 `json:"cols"`
}

func encodeSize(size Size) []byte {
	data := make([]byte, 4)
	binary.BigEndian.PutUint16(data, size.Rows)
	binary.BigEndian.PutUint16(data[2:], size.Cols)
	return data
}

func decodeSize(data []byte) (Size, error) {
	if len(data) != 4 {
		return Size{}, errors.New("invalid terminal size frame")
	}
	size := Size{Rows: binary.BigEndian.Uint16(data), Cols: binary.BigEndian.Uint16(data[2:])}
	if size.Rows == 0 || size.Cols == 0 {
		return Size{}, errors.New("terminal dimensions must be positive")
	}
	return size, nil
}

type ExitError struct{ Code int }

func (e *ExitError) Error() string { return "remote program exited unsuccessfully" }
func (e *ExitError) ExitCode() int { return e.Code }

func encodeCounter(counter uint64) []byte {
	return binary.BigEndian.AppendUint64(nil, counter)
}
