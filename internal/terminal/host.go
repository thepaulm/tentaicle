package terminal

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"regexp"
	"sort"
	"sync"
	"syscall"
	"time"
)

// Host owns the PTYs shared by local and remote attachments.
type Host struct {
	mu        sync.Mutex
	ctx       context.Context
	cancel    context.CancelFunc
	program   Program
	runs      map[string]*runningProgram
	defaultID string
	closed    bool
}

type subscriber struct {
	ctx      context.Context
	cancel   context.CancelCauseFunc
	output   chan outputChunk
	resync   bool
	filter   replayFilter
	released chan struct{}
	location string
	position uint64
}

type runningProgram struct {
	stop       context.CancelFunc
	session    *Session
	info       SessionInfo
	finished   time.Time
	done       chan struct{}
	mu         sync.Mutex
	history    history
	subscriber *subscriber
	code       int
	resume     *resumeState
}

func NewHost(ctx context.Context, program Program) *Host {
	ctx, cancel := context.WithCancel(ctx)
	return &Host{ctx: ctx, cancel: cancel, program: program, runs: make(map[string]*runningProgram)}
}

const sessionLimit = 8
const recoveryWindow = 60 * time.Second
const counterSize = 8

type outputChunk struct {
	data     []byte
	position uint64
}

type resumeState struct {
	key, device string
	until       time.Time
	sequence    uint64
	applied     int
}

const exitRetention = 10 * time.Minute

var sessionName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
var errTakenOver = errors.New("terminal taken over by another client")

type SessionInfo struct {
	ID        string    `json:"id"`
	Name      string    `json:"name,omitempty"`
	Created   time.Time `json:"created"`
	State     string    `json:"state"`
	Default   bool      `json:"default,omitempty"`
	AgentType string    `json:"agent_type,omitempty"`
}

func (host *Host) Close() {
	host.mu.Lock()
	host.closed = true
	host.cancel()
	runs := make([]*runningProgram, 0, len(host.runs))
	for _, run := range host.runs {
		runs = append(runs, run)
	}
	host.mu.Unlock()
	for _, run := range runs {
		<-run.done
	}
}

// All session membership changes are serialized under host.mu.
func (host *Host) prune() {
	var exited []*runningProgram
	for id, run := range host.runs {
		select {
		case <-run.done:
			if run.subscriber != nil || run.resume != nil && time.Now().Before(run.resume.until) {
				continue
			}
			if time.Since(run.finished) >= exitRetention {
				delete(host.runs, id)
			} else {
				exited = append(exited, run)
			}
		default:
		}
	}
	sort.Slice(exited, func(i, j int) bool { return exited[i].finished.Before(exited[j].finished) })
	for _, run := range exited[:max(0, len(exited)-sessionLimit)] {
		delete(host.runs, run.info.ID)
	}
}

func (host *Host) runningCount() int {
	count := 0
	for _, run := range host.runs {
		select {
		case <-run.done:
		default:
			count++
		}
	}
	return count
}

func (host *Host) find(target string) *runningProgram {
	if run := host.runs[target]; run != nil {
		return run
	}
	for _, run := range host.runs {
		if run.info.Name == target {
			return run
		}
	}
	return nil
}

func (host *Host) Sessions() []SessionInfo {
	return host.sessions(false)
}

func (host *Host) sessions(detectAgents bool) []SessionInfo {
	host.mu.Lock()
	host.prune()
	result := make([]SessionInfo, 0, len(host.runs))
	active := make(map[string]*Session)
	for _, run := range host.runs {
		info := run.info
		info.State = "detached"
		select {
		case <-run.done:
			info.State = "exited"
		default:
			if detectAgents {
				info.Default = info.ID == host.defaultID
				active[info.ID] = run.session
			}
			if run.subscriber != nil {
				info.State = "attached " + run.subscriber.location
			} else if run.resume != nil && time.Now().Before(run.resume.until) {
				info.State = "reconnecting remotely"
			}
		}
		result = append(result, info)
	}
	host.mu.Unlock()
	for i := range result {
		if session := active[result[i].ID]; session != nil {
			result[i].AgentType = session.foregroundAgent()
		}
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Created.Before(result[j].Created) })
	return result
}

func (host *Host) terminate(ctx context.Context, target string) error {
	host.mu.Lock()
	host.prune()
	run := host.find(target)
	host.mu.Unlock()
	if run == nil {
		return errors.New("session not found")
	}
	// Once accepted, termination must finish even if the requester disconnects.
	run.stop()
	select {
	case <-run.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (host *Host) subscribe(ctx context.Context, start Start, location, device string, program Program) (*runningProgram, *subscriber, []byte, bool, error) {
	for {
		host.mu.Lock()
		if host.closed || ctx.Err() != nil || host.ctx.Err() != nil {
			host.mu.Unlock()
			return nil, nil, nil, false, errors.New("terminal host stopped")
		}
		host.prune()
		var run *runningProgram
		switch start.Action {
		case "":
			run = host.runs[host.defaultID]
			if run != nil && run.subscriber == nil {
				select {
				case <-run.done:
					run = nil
				default:
				}
			}
		case "resume":
			for _, candidate := range host.runs {
				if state := candidate.resume; state != nil && state.key == start.Key && state.device == device &&
					(candidate.subscriber != nil || time.Now().Before(state.until)) {
					run = candidate
					break
				}
			}
			if run == nil {
				host.mu.Unlock()
				return nil, nil, nil, false, errors.New("terminal recovery window expired")
			}
		case "attach":
			run = host.find(start.Target)
			if run == nil {
				host.mu.Unlock()
				return nil, nil, nil, false, errors.New("session not found")
			}
		}
		if run != nil && run.subscriber != nil {
			previous := run.subscriber
			if start.Action == "resume" {
				host.mu.Unlock()
				return nil, nil, nil, false, errors.New("previous connection is still closing")
			}
			if !start.Takeover {
				host.mu.Unlock()
				return nil, nil, nil, false, errors.New("session already attached; use --takeover to attach anyway")
			}
			previous.cancel(errTakenOver)
			host.mu.Unlock()
			select {
			case <-previous.released:
				continue
			case <-ctx.Done():
				return nil, nil, nil, false, ctx.Err()
			}
		}
		if run != nil && run.resume != nil && time.Now().Before(run.resume.until) && start.Action != "resume" && !start.Takeover {
			host.mu.Unlock()
			return nil, nil, nil, false, errors.New("session is waiting for its remote client; use --takeover to attach anyway")
		}
		fresh := run == nil
		var runCtx context.Context
		if fresh {
			if host.runningCount() >= sessionLimit || len(host.runs) >= sessionLimit*3 {
				host.mu.Unlock()
				return nil, nil, nil, false, errors.New("session limit reached")
			}
			if start.Name != "" && host.find(start.Name) != nil {
				host.mu.Unlock()
				return nil, nil, nil, false, errors.New("session name already exists")
			}
			start.id = "s-" + rand.Text()
			for host.find(start.id) != nil || start.id == start.Name {
				start.id = "s-" + rand.Text()
			}
			session, err := Launch(program, start)
			if err != nil {
				host.mu.Unlock()
				return nil, nil, nil, false, errors.New("could not start the configured program")
			}
			var stop context.CancelFunc
			runCtx, stop = context.WithCancel(host.ctx)
			run = &runningProgram{session: session, done: make(chan struct{}), stop: stop, info: SessionInfo{ID: start.id, Name: start.Name, Created: time.Now()}}
			host.runs[start.id] = run
			if start.Action == "" {
				host.defaultID = start.id
			}
		}
		subCtx, cancel := context.WithCancelCause(ctx)
		sub := &subscriber{ctx: subCtx, cancel: cancel, output: make(chan outputChunk, 4), released: make(chan struct{}), location: location}
		run.mu.Lock()
		var replay []byte
		var truncated bool
		sub.position = run.history.position
		if start.Action == "resume" {
			if start.Offset > sub.position {
				run.mu.Unlock()
				host.mu.Unlock()
				cancel(nil)
				return nil, nil, nil, false, errors.New("invalid terminal recovery offset")
			}
			replay, truncated = run.history.since(start.Offset)
		} else {
			run.resume = nil
			if start.Key != "" {
				run.resume = &resumeState{key: start.Key, device: device}
			}
			if !fresh {
				replay, truncated = run.history.snapshot()
			}
		}
		sub.filter = run.history.filter
		sub.resync = sub.filter.state != 0 || sub.filter.utf8 != 0
		run.subscriber = sub
		run.mu.Unlock()
		if fresh {
			go run.pump(runCtx)
		}
		host.mu.Unlock()
		return run, sub, replay, truncated, nil
	}
}

func (host *Host) unsubscribe(run *runningProgram, sub *subscriber, keep bool) {
	sub.cancel(nil)
	host.mu.Lock()
	defer host.mu.Unlock()
	run.mu.Lock()
	run.subscriber = nil
	if run.resume != nil {
		if keep {
			run.resume.until = time.Now().Add(recoveryWindow)
		} else {
			run.resume = nil
		}
	}
	run.mu.Unlock()
	close(sub.released)
}

func (run *runningProgram) pump(ctx context.Context) {
	defer close(run.done)
	defer run.stop()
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
	buffer := make([]byte, maxPayload-counterSize)
	for {
		n, err := run.session.PTY.Read(buffer)
		if n > 0 {
			live := buffer[:n]
			run.mu.Lock()
			run.history.append(buffer[:n])
			position := run.history.position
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
			if sub != nil {
				chunk := outputChunk{data: append([]byte(nil), live...), position: position}
				select {
				case sub.output <- chunk:
				default:
					// Give a temporarily slow terminal time to drain. A permanently stalled
					// client relinquishes the PTY so jobs can continue producing output.
					timer := time.NewTimer(5 * time.Second)
					select {
					case sub.output <- chunk:
					case <-sub.ctx.Done():
					case <-ctx.Done():
					case <-timer.C:
						sub.cancel(errors.New("terminal output stalled"))
					}
					timer.Stop()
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
	run.finished = time.Now()
}
