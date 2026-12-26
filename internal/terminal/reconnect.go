package terminal

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"
)

// RemoteConnection is a newly authorized data channel. Close releases both
// signaling and the peer connection.
type RemoteConnection struct {
	Context context.Context
	Wire    Wire
	Close   func()
}

type Reconnect func(context.Context) (RemoteConnection, error)

type recoveryDenied struct{ error }

func EndReconnect(err error) (RemoteConnection, error) {
	return RemoteConnection{}, recoveryDenied{err}
}

var errDetachedOffline = errors.New("terminal detached during reconnect")

type reconnectWire struct {
	mu                             sync.Mutex
	sendMu                         sync.Mutex
	current                        RemoteConnection
	dial                           Reconnect
	recovering                     func(bool)
	key                            string
	size                           Size
	pending                        [][]byte
	pendingBytes                   int
	sequence, acknowledged, offset uint64
	generation                     uint64
	online, ready                  bool
	changed                        chan struct{}
	rendered                       chan struct{}
}

func ReconnectingClient(ctx context.Context, initial RemoteConnection, dial Reconnect, input, output *os.File, start Start) error {
	return withReconnect(initial, dial, start, nil, func(wire Wire, start Start) error {
		return ClientSession(ctx, wire, input, output, start)
	})
}

func withReconnect(initial RemoteConnection, dial Reconnect, start Start, recovering func(bool), run func(Wire, Start) error) error {
	start.Key = rand.Text()
	wire := &reconnectWire{current: initial, dial: dial, recovering: recovering, key: start.Key, online: true, changed: make(chan struct{}), rendered: make(chan struct{})}
	defer func() {
		if wire.current.Close != nil {
			wire.current.Close()
		}
	}()
	err := run(wire, start)
	if errors.Is(err, errDetachedOffline) {
		return nil
	}
	return err
}

func (w *reconnectWire) notify() {
	close(w.changed)
	w.changed = make(chan struct{})
}

func (w *reconnectWire) offline() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return !w.online || w.current.Context.Err() != nil
}

func (w *reconnectWire) Send(ctx context.Context, data []byte) error {
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	kind := data[1]
	w.mu.Lock()
	switch kind {
	case frameStart:
		var start Start
		if err := json.Unmarshal(data[2:], &start); err != nil {
			w.mu.Unlock()
			return err
		}
		w.size = start.Size
	case frameResize:
		size, err := decodeSize(data[2:])
		if err != nil {
			w.mu.Unlock()
			return err
		}
		w.size = size
	case frameInput:
		for w.pendingBytes+len(data)-2 > 64*1024 {
			change := w.changed
			w.mu.Unlock()
			w.sendMu.Unlock()
			select {
			case <-change:
			case <-ctx.Done():
			}
			w.sendMu.Lock()
			if err := ctx.Err(); err != nil {
				return err
			}
			w.mu.Lock()
		}
		w.sequence++
		payload := append(encodeCounter(w.sequence), data[2:]...)
		data = append([]byte{frameVersion, frameSequencedInput}, payload...)
		w.pending = append(w.pending, data)
		w.pendingBytes += len(data) - 2 - counterSize
	}
	online, ready, conn, generation := w.online, w.ready, w.current, w.generation
	w.mu.Unlock()
	if !online || conn.Context.Err() != nil {
		if kind == frameDisconnect {
			return errDetachedOffline
		}
		if ready {
			return nil
		}
		return conn.Context.Err()
	}
	err := sendRemote(ctx, conn, data)
	if err == nil || !ready || ctx.Err() != nil {
		return err
	}
	// Receive owns reconnection. Keep unacknowledged input and the latest size.
	w.mu.Lock()
	if w.generation == generation {
		w.online = false
		w.notify()
	}
	w.mu.Unlock()
	if conn.Close != nil {
		conn.Close()
	}
	if kind == frameDisconnect {
		return errDetachedOffline
	}
	if kind == frameExitAck || kind == frameDetached {
		return err
	}
	return nil
}

func sendRemote(ctx context.Context, conn RemoteConnection, data []byte) error {
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	stop := context.AfterFunc(conn.Context, cancel)
	defer func() { stop(); cancel() }()
	return conn.Wire.Send(call, data)
}

func (w *reconnectWire) Drain(ctx context.Context) error {
	w.mu.Lock()
	conn := w.current
	w.mu.Unlock()
	if drain, ok := conn.Wire.(interface{ Drain(context.Context) error }); ok {
		return drain.Drain(ctx)
	}
	return nil
}

func (w *reconnectWire) acknowledge(sequence uint64) error {
	if sequence < w.acknowledged || sequence > w.sequence {
		return errors.New("invalid terminal input acknowledgment")
	}
	for w.acknowledged < sequence {
		w.pendingBytes -= len(w.pending[0]) - 2 - counterSize
		w.pending[0] = nil
		w.pending = w.pending[1:]
		w.acknowledged++
	}
	w.notify()
	return nil
}

func (w *reconnectWire) Receive(ctx context.Context) ([]byte, error) {
	for {
		w.mu.Lock()
		conn, ready := w.current, w.ready
		w.mu.Unlock()
		call, cancel := context.WithCancel(ctx)
		stop := context.AfterFunc(conn.Context, cancel)
		data, err := conn.Wire.Receive(call)
		stop()
		cancel()
		if err != nil {
			if !ready || ctx.Err() != nil {
				return nil, err
			}
			if err := w.recover(ctx); err != nil {
				return nil, err
			}
			continue
		}
		if len(data) < 2 || data[0] != frameVersion {
			return data, nil
		}
		switch data[1] {
		case frameReady:
			if ready || len(data) != 2+counterSize || binary.BigEndian.Uint64(data[2:]) != 0 {
				return nil, errors.New("agent did not confirm sequenced terminal input")
			}
			w.mu.Lock()
			w.ready = true
			w.mu.Unlock()
			return data[:2], nil
		case frameInputAck:
			if len(data) != 2+counterSize {
				return nil, errors.New("invalid terminal input acknowledgment")
			}
			w.mu.Lock()
			err := w.acknowledge(binary.BigEndian.Uint64(data[2:]))
			w.mu.Unlock()
			if err != nil {
				return nil, err
			}
		default:
			return data, nil
		}
	}
}

func (w *reconnectWire) outputRendered(ctx context.Context, offset uint64) error {
	w.mu.Lock()
	if offset < w.offset {
		w.mu.Unlock()
		return errors.New("terminal output offset moved backwards")
	}
	w.offset = offset
	w.mu.Unlock()
	select {
	case w.rendered <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (w *reconnectWire) recover(ctx context.Context) error {
	if w.recovering != nil {
		w.recovering(true)
		defer w.recovering(false)
	}
	w.mu.Lock()
	w.online = false
	previous := w.current
	w.generation++
	w.notify()
	w.mu.Unlock()
	if previous.Close != nil {
		previous.Close()
	}
	recovery, cancel := context.WithTimeout(ctx, recoveryWindow)
	defer cancel()
	var last error
	for recovery.Err() == nil {
		conn, err := w.dial(recovery)
		var denied recoveryDenied
		if errors.As(err, &denied) {
			return denied.error
		}
		if err == nil {
			err = w.resume(recovery, conn)
			if err == nil {
				return nil
			}
			if conn.Close != nil {
				conn.Close()
			}
			var rejected *requestError
			if errors.As(err, &rejected) && rejected.Error() != "terminal: previous connection is still closing" {
				return err
			}
		}
		last = err
		select {
		case <-recovery.Done():
		case <-time.After(300 * time.Millisecond):
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("could not reconnect within %s: %w", recoveryWindow, last)
}

func (w *reconnectWire) resume(ctx context.Context, conn RemoteConnection) error {
	w.mu.Lock()
	start := Start{Action: "resume", Key: w.key, Size: w.size, Offset: w.offset, Term: "xterm-256color"}
	w.mu.Unlock()
	kind, data, err := request(ctx, conn.Wire, start)
	if err != nil {
		return err
	}
	if kind != frameReady || len(data) != counterSize {
		return errors.New("agent did not confirm terminal recovery")
	}
	w.mu.Lock()
	if err := w.acknowledge(binary.BigEndian.Uint64(data)); err != nil {
		w.mu.Unlock()
		return err
	}
	generation := w.generation
	w.current = conn
	w.mu.Unlock()
	// Receive handles the agent's acknowledgments while queued input is resent.
	go w.resend(conn, generation)
	return nil
}

func (w *reconnectWire) resend(conn RemoteConnection, generation uint64) {
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	w.mu.Lock()
	pending := append([][]byte(nil), w.pending...)
	w.mu.Unlock()
	for _, frame := range pending {
		if err := sendRemote(conn.Context, conn, frame); err != nil {
			if conn.Close != nil {
				conn.Close()
			}
			return
		}
	}
	w.mu.Lock()
	size := w.size
	w.mu.Unlock()
	if err := sendRemote(conn.Context, conn, append([]byte{frameVersion, frameResize}, encodeSize(size)...)); err != nil {
		if conn.Close != nil {
			conn.Close()
		}
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.generation == generation {
		w.online = true
		w.notify()
	}
}
