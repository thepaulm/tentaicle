package terminal

import (
	"context"
	"errors"
	"io"
	"sync"
	"syscall"
)

// Host owns a single PTY across successive authenticated attachments. Only the
// agent's lifetime context or explicit program exit ends a running shell.
type Host struct {
	mu               sync.Mutex
	ctx              context.Context
	cancel           context.CancelFunc
	program          Program
	run              *runningProgram
	attached, closed bool
}

type subscriber struct {
	ctx    context.Context
	cancel context.CancelFunc
	output chan []byte
	resync bool
	filter replayFilter
}

type runningProgram struct {
	session    *Session
	done       chan struct{}
	mu         sync.Mutex
	history    history
	subscriber *subscriber
	code       int
}

func NewHost(ctx context.Context, program Program) *Host {
	ctx, cancel := context.WithCancel(ctx)
	return &Host{ctx: ctx, cancel: cancel, program: program}
}

func (host *Host) Close() {
	host.mu.Lock()
	host.closed = true
	host.cancel()
	run := host.run
	host.mu.Unlock()
	if run != nil {
		run.session.Close()
		<-run.done
	}
}

func (host *Host) subscribe(start Start) (*runningProgram, *subscriber, []byte, bool, error) {
	host.mu.Lock()
	defer host.mu.Unlock()
	if host.closed || host.ctx.Err() != nil {
		return nil, nil, nil, false, errors.New("terminal host stopped")
	}
	if host.attached {
		return nil, nil, nil, false, errors.New("terminal already attached")
	}
	run := host.run
	if run != nil {
		select {
		case <-run.done:
			run = nil
		default:
		}
	}
	newRun := run == nil
	if newRun {
		session, err := Launch(host.program, start)
		if err != nil {
			return nil, nil, nil, false, err
		}
		run = &runningProgram{session: session, done: make(chan struct{})}
		host.run = run
	}
	ctx, cancel := context.WithCancel(host.ctx)
	sub := &subscriber{ctx: ctx, cancel: cancel, output: make(chan []byte, 4)}
	run.mu.Lock()
	var replay []byte
	var truncated bool
	if !newRun {
		replay, truncated = run.history.snapshot()
	}
	sub.filter = run.history.filter
	sub.resync = sub.filter.state != 0 || sub.filter.utf8 != 0
	run.subscriber = sub
	run.mu.Unlock()
	host.attached = true
	if newRun {
		go run.pump(host.ctx)
	}
	return run, sub, replay, truncated, nil
}

func (host *Host) unsubscribe(run *runningProgram, sub *subscriber) {
	sub.cancel()
	host.mu.Lock()
	defer host.mu.Unlock()
	run.mu.Lock()
	if run.subscriber == sub {
		run.subscriber = nil
	}
	run.mu.Unlock()
	host.attached = false
}

func (run *runningProgram) pump(ctx context.Context) {
	defer close(run.done)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-run.session.Done():
			run.session.Finish()
		case <-ctx.Done():
			run.session.Close()
		}
	}()
	buffer := make([]byte, maxPayload)
	for {
		n, err := run.session.PTY.Read(buffer)
		if n > 0 {
			live := buffer[:n]
			run.mu.Lock()
			run.history.append(buffer[:n])
			sub := run.subscriber
			if sub != nil && sub.resync {
				// A replay snapshot contains only complete control sequences.
				// Drop the live remainder of any sequence in progress at attach.
				live = nil
				for index, value := range buffer[:n] {
					sub.filter.step(value)
					if sub.filter.state == 0 && sub.filter.utf8 == 0 {
						sub.resync = false
						live = buffer[index+1 : n]
						break
					}
				}
			}
			run.mu.Unlock()
			if sub != nil && len(live) > 0 {
				chunk := append([]byte(nil), live...)
				select {
				case sub.output <- chunk:
				case <-sub.ctx.Done():
				case <-ctx.Done():
				}
			}
		}
		if err != nil {
			if !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
				run.session.Close()
			}
			break
		}
	}
	// A program may close its own terminal before exiting. Such a process can
	// no longer serve this session and must not leave the pump waiting forever.
	select {
	case <-run.session.Done():
	default:
		run.session.Close()
	}
	<-finished
	run.code = run.session.ExitCode()
	run.session.Close()
}
