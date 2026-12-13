package terminal

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os/exec"
	"os/user"
	"sync"
	"syscall"
	"time"
)

// Exec runs one command without a PTY and passes its bytes through untouched,
// like `ssh host cmd`. Tools such as `hc machine add --via` use it as a transport.

const maxExecCommand = 8192

func validateExec(start Start) error {
	if start.Command == "" || len(start.Command) > maxExecCommand || start.Target != "" || start.Name != "" ||
		start.Takeover || start.Key != "" || start.Offset != 0 || len(start.Lang) > 128 {
		return errors.New("invalid exec request")
	}
	for _, r := range start.Command {
		if r == 0 {
			return errors.New("invalid exec request")
		}
	}
	for _, r := range start.Lang {
		if r < 32 || r == 127 || r == '=' {
			return errors.New("invalid exec request")
		}
	}
	return nil
}

func (host *Host) serveExec(ctx context.Context, wire Wire, start Start) error {
	if !host.program.AllowExec {
		return rejectTerminal(ctx, wire, errors.New("exec is disabled on this agent; start it with --allow-exec"))
	}
	account, err := user.Current()
	if err != nil {
		return rejectTerminal(ctx, wire, err)
	}
	shell := loginShell(account)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, shell, "-c", start.Command)
	cmd.Dir = account.HomeDir
	cmd.Env = []string{"HOME=" + account.HomeDir, "USER=" + account.Username, "LOGNAME=" + account.Username,
		"PATH=" + defaultPath, "SHELL=" + shell}
	if start.Lang != "" {
		cmd.Env = append(cmd.Env, "LANG="+start.Lang)
	}
	// Own process group so a dropped connection stops the command and its children.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Second
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return rejectTerminal(ctx, wire, err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return rejectTerminal(ctx, wire, err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return rejectTerminal(ctx, wire, err)
	}
	if err := cmd.Start(); err != nil {
		return rejectTerminal(ctx, wire, err)
	}
	defer func() { cancel(); cmd.Wait() }()
	if err := send(ctx, wire, frameReady, nil); err != nil {
		return err
	}

	failed := make(chan error, 1)
	fail := func(err error) {
		select {
		case failed <- err:
		default:
		}
		cancel()
	}
	ack := make(chan struct{}, 1)
	go func() {
		for {
			kind, payload, err := receive(ctx, wire)
			if err != nil {
				fail(err)
				return
			}
			switch kind {
			case frameInput:
				// A command that stopped reading stdin drops further input, as ssh does.
				stdin.Write(payload)
			case frameInputClose:
				stdin.Close()
			case frameExitAck:
				ack <- struct{}{}
				return
			case frameDisconnect:
				fail(errDisconnected)
				return
			default:
				fail(errors.New("unexpected client exec frame"))
				return
			}
		}
	}()

	var pumps sync.WaitGroup
	pump := func(r io.Reader, kind byte) {
		defer pumps.Done()
		buffer := make([]byte, maxPayload)
		for {
			n, err := r.Read(buffer)
			if n > 0 {
				if err := send(ctx, wire, kind, buffer[:n]); err != nil {
					fail(err)
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	pumps.Add(2)
	go pump(stdout, frameOutput)
	go pump(stderr, frameExecStderr)
	pumps.Wait()
	waitErr := cmd.Wait()
	select {
	case err := <-failed:
		return err
	default:
	}
	code := 0
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) {
		code = exitErr.ExitCode()
		if status, ok := exitErr.Sys().(syscall.WaitStatus); ok && status.Signaled() {
			code = 128 + int(status.Signal())
		}
	} else if waitErr != nil {
		code = 1
	}
	data := make([]byte, 4)
	binary.BigEndian.PutUint32(data, uint32(code))
	if err := send(ctx, wire, frameExit, data); err != nil {
		return err
	}
	ackCtx, done := context.WithTimeout(ctx, 5*time.Second)
	defer done()
	select {
	case <-ack:
		return nil
	case err := <-failed:
		return err
	case <-ackCtx.Done():
		return errors.New("exec exit acknowledgment not received")
	}
}

// RunExec sends stdin to a remote command and copies its stdout and stderr
// until it exits, returning its exit status.
func RunExec(ctx context.Context, wire Wire, start Start, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	start.Action = "exec"
	kind, payload, err := request(ctx, wire, start)
	if err != nil {
		return 0, err
	}
	if kind != frameReady || len(payload) != 0 {
		return 0, errors.New("expected exec ready frame")
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		buffer := make([]byte, maxPayload)
		for {
			n, err := stdin.Read(buffer)
			if n > 0 && send(ctx, wire, frameInput, buffer[:n]) != nil {
				return
			}
			if err != nil {
				send(ctx, wire, frameInputClose, nil)
				return
			}
		}
	}()
	for {
		kind, payload, err := receive(ctx, wire)
		if err != nil {
			return 0, err
		}
		switch kind {
		case frameOutput:
			_, err = stdout.Write(payload)
		case frameExecStderr:
			_, err = stderr.Write(payload)
		case frameExit:
			if len(payload) != 4 {
				return 0, errors.New("invalid exec exit frame")
			}
			if err := send(ctx, wire, frameExitAck, nil); err != nil {
				return 0, err
			}
			flush(ctx, wire)
			return int(binary.BigEndian.Uint32(payload)), nil
		default:
			return 0, errors.New("unexpected exec frame")
		}
		if err != nil {
			return 0, err
		}
	}
}
