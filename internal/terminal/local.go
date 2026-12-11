package terminal

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const socketName = "agent.sock"

func localSocketPath(dir string) string {
	path := filepath.Join(dir, socketName)
	// Darwin has 104 bytes for a Unix socket address. Named agent identities
	// can use a short socket filename in the same private state tree.
	parent := filepath.Dir(dir)
	if len(path) < 104 || filepath.Base(parent) != "agents" {
		return path
	}
	info, err := os.Stat(parent)
	if err != nil || info.Mode().Perm()&0077 != 0 {
		return path
	}
	digest := sha256.Sum256([]byte(filepath.Base(dir)))
	return filepath.Join(parent, "."+hex.EncodeToString(digest[:8])+".sock")
}

type localWire struct {
	conn   *net.UnixConn
	sendMu sync.Mutex
}

func withDeadline(ctx context.Context, set func(time.Time) error, operation func() error) error {
	deadline, _ := ctx.Deadline()
	if err := set(deadline); err != nil {
		return err
	}
	complete := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = set(time.Now()); close(complete) })
	defer func() {
		if !stop() {
			<-complete
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}
	err := operation()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (w *localWire) Send(ctx context.Context, frame []byte) error {
	if len(frame) < 2 || len(frame) > maxFrameSize {
		return errors.New("invalid local terminal frame size")
	}
	data := make([]byte, 2+len(frame))
	binary.BigEndian.PutUint16(data, uint16(len(frame)))
	copy(data[2:], frame)
	w.sendMu.Lock()
	defer w.sendMu.Unlock()
	return withDeadline(ctx, w.conn.SetWriteDeadline, func() error {
		_, err := w.conn.Write(data)
		return err
	})
}

func (w *localWire) Receive(ctx context.Context) ([]byte, error) {
	var data []byte
	err := withDeadline(ctx, w.conn.SetReadDeadline, func() error {
		var header [2]byte
		if _, err := io.ReadFull(w.conn, header[:]); err != nil {
			return err
		}
		length := int(binary.BigEndian.Uint16(header[:]))
		if length < 2 || length > maxFrameSize {
			return errors.New("invalid local terminal frame size")
		}
		data = make([]byte, length)
		_, err := io.ReadFull(w.conn, data)
		return err
	})
	return data, err
}

func DialLocal(ctx context.Context, dir string) (Wire, io.Closer, error) {
	conn, err := (&net.Dialer{}).DialContext(ctx, "unix", localSocketPath(dir))
	if err != nil {
		return nil, nil, fmt.Errorf("connect to local agent: %w", err)
	}
	socket := conn.(*net.UnixConn)
	if !sameUser(socket) {
		conn.Close()
		return nil, nil, errors.New("agent belongs to a different OS user")
	}
	return &localWire{conn: socket}, socket, nil
}

type LocalEndpoint struct {
	stop context.CancelFunc
	done chan struct{}
}

// ListenLocal requires the caller to hold the agent's exclusive state lock.
func ListenLocal(ctx context.Context, dir string, host *Host, shutdown context.CancelFunc) (*LocalEndpoint, error) {
	path := localSocketPath(dir)
	if info, err := os.Lstat(path); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, errors.New("agent socket path already exists and is not a socket")
		}
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	listener, err := bindLocal(path)
	if err != nil {
		return nil, err
	}
	ctx, stop := context.WithCancel(ctx)
	endpoint := &LocalEndpoint{stop: stop, done: make(chan struct{})}
	go func() {
		defer close(endpoint.done)
		defer func() {
			if listener != nil {
				listener.Close()
			}
		}()
		var workers sync.WaitGroup
		defer workers.Wait()
		slots := make(chan struct{}, 16)
		for ctx.Err() == nil {
			if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) && listener != nil {
				listener.Close()
				listener = nil
			}
			if listener == nil {
				listener, err = bindLocal(path)
				if err != nil {
					select {
					case <-ctx.Done():
					case <-time.After(time.Second):
					}
					continue
				}
			}
			_ = listener.SetDeadline(time.Now().Add(time.Second))
			conn, err := listener.AcceptUnix()
			if err != nil {
				continue
			}
			if !sameUser(conn) {
				conn.Close()
				continue
			}
			select {
			case slots <- struct{}{}:
				workers.Go(func() {
					defer func() { <-slots; conn.Close() }()
					_ = host.serve(ctx, &localWire{conn: conn}, "locally", "", shutdown)
				})
			default:
				conn.Close()
			}
		}
	}()
	return endpoint, nil
}

func bindLocal(path string) (*net.UnixListener, error) {
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, fmt.Errorf("listen for local sessions: %w", err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		listener.Close()
		return nil, err
	}
	return listener, nil
}

func (e *LocalEndpoint) Close() { e.stop(); <-e.done }
