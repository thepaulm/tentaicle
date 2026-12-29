package terminal

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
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
	return host.AttachDevice(ctx, wire, "")
}

func (host *Host) AttachDevice(ctx context.Context, wire Wire, device string) error {
	return host.serve(ctx, wire, "remotely", device, nil)
}

func (host *Host) serve(ctx context.Context, wire Wire, location, device string, shutdown context.CancelFunc) error {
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
	if start == (Start{Action: "stop"}) && shutdown != nil {
		if err := completeRequest(ctx, wire, frameReady, nil); err != nil {
			return err
		}
		shutdown()
		return nil
	}
	if start.Action == "exec" {
		if err := validateExec(start); err != nil {
			return rejectTerminal(ctx, wire, err)
		}
		return host.serveExec(ctx, wire, start)
	}
	// Only the Unix socket's same-user clients can select a session program.
	if start.Action == "new-agent" && location != "locally" {
		return rejectTerminal(ctx, wire, errors.New("choosing a session program requires a local connection"))
	}
	if err := validateRequest(start, device); err != nil {
		return rejectTerminal(ctx, wire, err)
	}
	switch start.Action {
	case "list":
		data, err := json.Marshal(host.sessions(true))
		if err != nil {
			return err
		}
		return completeRequest(ctx, wire, frameSessions, data)
	case "terminate":
		if err := host.terminate(ctx, start.Target); err != nil {
			return rejectTerminal(ctx, wire, err)
		}
		return completeRequest(ctx, wire, frameReady, nil)
	}
	program := host.program
	if start.Action == "new-agent" {
		program = AgentProgram(ctx, start.Command)
		program.Dir = host.program.Dir
		if err := CheckAgentCommand(ctx, program); err != nil {
			return rejectTerminal(ctx, wire, err)
		}
	}
	run, sub, replay, truncated, err := host.subscribe(ctx, start, location, device, program)
	if err != nil {
		return rejectTerminal(ctx, wire, err)
	}
	var workers sync.WaitGroup
	keep := start.Key != ""
	defer func() {
		cancel()
		sub.cancel(nil)
		workers.Wait()
		host.unsubscribe(run, sub, keep)
	}()
	attachmentCtx := sub.ctx
	if err := redraw(run.session, start.Size); err != nil {
		select {
		case <-run.session.Done():
		default:
			return err
		}
	}
	var ready []byte
	if run.resume != nil {
		ready = encodeCounter(run.resume.sequence)
	}
	if err := send(ctx, wire, frameReady, ready); err != nil {
		return err
	}
	inputDone, outputDone := make(chan error, 1), make(chan error, 1)
	ack := make(chan struct{}, 1)
	var exiting atomic.Bool
	workers.Add(2)
	go func() {
		defer workers.Done()
		inputDone <- readAttachment(attachmentCtx, wire, run.session, run.resume, start.Size, &exiting, ack)
	}()
	go func() {
		defer workers.Done()
		outputDone <- writeAttachment(attachmentCtx, wire, run, sub, replay, truncated, start.Action == "resume", &exiting, ack)
	}()
	var result error
	select {
	case result = <-inputDone:
	case result = <-outputDone:
	case <-attachmentCtx.Done():
		result = attachmentCtx.Err()
	}
	sub.cancel(nil)
	workers.Wait()
	if errors.Is(context.Cause(attachmentCtx), errTakenOver) {
		keep = false
		return rejectTerminal(ctx, wire, errTakenOver)
	}
	var exit *ExitError
	if result == nil || errors.As(result, &exit) {
		keep = false
	}
	if errors.Is(result, errDisconnected) {
		keep = false
		// All preceding input has been applied before confirming detach.
		return completeRequest(ctx, wire, frameDetached, nil)
	}
	return result
}

func validateRequest(start Start, device string) error {
	if start.Key != "" && (device == "" || len(start.Key) != 26 || !sessionName.MatchString(start.Key)) ||
		start.Key == "" && start.Offset != 0 {
		return errors.New("invalid terminal recovery parameters")
	}
	if start.Action != "resume" && start.Offset != 0 {
		return errors.New("unexpected terminal recovery offset")
	}
	switch start.Action {
	case "":
		if start.Target == "" && start.Name == "" && !start.Takeover {
			return validateStart(start)
		}
	case "new":
		if start.Target == "" && !start.Takeover && (start.Name == "" || sessionName.MatchString(start.Name)) {
			return validateStart(start)
		}
	case "new-agent":
		if start.Target == "" && !start.Takeover && start.Key == "" && sessionName.MatchString(start.Name) &&
			strings.TrimSpace(start.Command) != "" && !strings.ContainsRune(start.Command, 0) {
			return validateStart(start)
		}
	case "attach":
		if start.Name == "" && sessionName.MatchString(start.Target) {
			return validateStart(start)
		}
	case "resume":
		if start.Key != "" && start.Target == "" && start.Name == "" && !start.Takeover {
			return validateStart(start)
		}
	case "list":
		if start.Key == "" && start.Target == "" && start.Name == "" && !start.Takeover {
			return nil
		}
	case "terminate":
		if start.Key == "" && start.Name == "" && !start.Takeover && sessionName.MatchString(start.Target) {
			return nil
		}
	}
	return errors.New("invalid session request")
}

func rejectTerminal(ctx context.Context, wire Wire, err error) error {
	reply, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = completeRequest(reply, wire, frameError, []byte(err.Error()))
	return err
}

func completeRequest(ctx context.Context, wire Wire, response byte, payload []byte) error {
	reply, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if err := send(reply, wire, response, payload); err != nil {
		return err
	}
	flush(reply, wire)
	kind, receipt, err := receive(reply, wire)
	if err != nil {
		return err
	}
	if kind != frameDetached || len(receipt) != 0 {
		return errors.New("expected terminal receipt")
	}
	return nil
}

func readAttachment(ctx context.Context, wire Wire, session *Session, resume *resumeState, size Size, exiting *atomic.Bool, ack chan<- struct{}) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		kind, payload, err := receive(ctx, wire)
		if err != nil {
			return err
		}
		switch kind {
		case frameSequencedInput:
			if resume == nil || len(payload) <= counterSize {
				return errors.New("invalid sequenced input")
			}
			sequence := binary.BigEndian.Uint64(payload)
			if sequence == resume.sequence+1 && !exiting.Load() {
				data := payload[counterSize:]
				if resume.applied > len(data) {
					return errors.New("invalid resumed input size")
				}
				n, err := writePTYProgress(ctx, session, data[resume.applied:])
				resume.applied += n
				if err != nil && !errors.Is(err, syscall.EIO) {
					return err
				}
				resume.sequence, resume.applied = sequence, 0
			} else if sequence > resume.sequence && !exiting.Load() {
				return errors.New("unexpected input sequence")
			}
			err = send(ctx, wire, frameInputAck, encodeCounter(resume.sequence))
		case frameInput:
			if resume != nil {
				return errors.New("expected sequenced terminal input")
			}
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

func writeAttachment(ctx context.Context, wire Wire, run *runningProgram, sub *subscriber, replay []byte, truncated, resuming bool, exiting *atomic.Bool, ack <-chan struct{}) error {
	if replay != nil {
		reset := "\x1b[0m\x1b[H\x1b[2J"
		if resuming && !truncated {
			// Abort any partial live escape that preceded the interrupted stream.
			reset = "\x18"
		}
		if err := send(ctx, wire, frameOutput, []byte(reset)); err != nil {
			return err
		}
	}
	if truncated {
		if err := send(ctx, wire, frameOutput, []byte("\r\n[tentaicle: earlier output discarded]\r\n")); err != nil {
			return err
		}
	}
	for len(replay) > 0 {
		n := replayChunkSize(replay)
		remaining := uint64(len(replay) - n)
		position := sub.position - min(sub.position, remaining)
		if err := sendOutput(ctx, wire, run.resume != nil, outputChunk{data: replay[:n], position: position}); err != nil {
			return err
		}
		replay = replay[n:]
	}
	for {
		select {
		case chunk := <-sub.output:
			if err := sendOutput(ctx, wire, run.resume != nil, chunk); err != nil {
				return err
			}
		case <-run.done:
			// The pump has completed every publish before closing done.
			for {
				select {
				case chunk := <-sub.output:
					if err := sendOutput(ctx, wire, run.resume != nil, chunk); err != nil {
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

func replayChunkSize(data []byte) int {
	limit := maxPayload - counterSize
	if len(data) <= limit {
		return len(data)
	}
	n := limit
	for data[n] >= 0x80 && data[n] <= 0xbf {
		n--
	}
	// The replay filter retains only complete display CSIs of up to 66 bytes.
	// Keep each one within the same frame so the client can resume at its boundary.
	if i := bytes.LastIndexByte(data[n-66:n], 0x1b); i >= 0 {
		start := n - 66 + i
		end := start + 2
		for end < n && (data[end] < 0x40 || data[end] > 0x7e) {
			end++
		}
		if end >= n {
			return start
		}
	}
	return n
}

func sendOutput(ctx context.Context, wire Wire, sequenced bool, chunk outputChunk) error {
	if sequenced {
		return send(ctx, wire, frameOffsetOutput, append(encodeCounter(chunk.position), chunk.data...))
	}
	if len(chunk.data) == 0 {
		return nil
	}
	return send(ctx, wire, frameOutput, chunk.data)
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
	_, err := writePTYProgress(ctx, session, data)
	return err
}

func writePTYProgress(ctx context.Context, session *Session, data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if err := session.PTY.SetWriteDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return written, err
		}
		n, err := session.PTY.Write(data)
		written += n
		data = data[n:]
		if errors.Is(err, os.ErrDeadlineExceeded) {
			continue
		}
		if err != nil {
			return written, err
		}
		if n == 0 {
			return written, io.ErrShortWrite
		}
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
