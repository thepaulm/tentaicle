package probe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"reflect"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
	"github.com/pion/webrtc/v4"
	"github.com/thepaulm/tentaicle/internal/terminal"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

type safeLog struct {
	mu sync.Mutex
	bytes.Buffer
}

func (capture *safeLog) Write(data []byte) (int, error) {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return capture.Buffer.Write(data)
}
func (capture *safeLog) contains(value string) bool {
	capture.mu.Lock()
	defer capture.mu.Unlock()
	return bytes.Contains(capture.Buffer.Bytes(), []byte(value))
}

func connectedTerminals(t *testing.T, ctx context.Context, logger *log.Logger) (peerChannel, peerChannel) {
	t.Helper()
	agent, err := newPeer(ctx, webrtc.Configuration{}, true, false, true, logger, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(agent.Close)
	client, err := newPeer(ctx, webrtc.Configuration{}, true, false, true, logger, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(client.Close)
	dc, err := client.pc.CreateDataChannel("tentaicle-terminal-v1", nil)
	if err != nil {
		t.Fatal(err)
	}
	client.setup(dc)
	offer, err := client.pc.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	local, err := localDescription(ctx, client.pc, offer)
	if err != nil {
		t.Fatal(err)
	}
	answer, err := answerOffer(ctx, agent.pc, *local)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.pc.SetRemoteDescription(*answer); err != nil {
		t.Fatal(err)
	}
	await := func(peer *probePeer) peerChannel {
		select {
		case channel := <-peer.ready:
			return channel
		case err := <-peer.failures:
			t.Fatal(err)
		case <-ctx.Done():
			t.Fatal("terminal channel did not open")
		}
		return peerChannel{}
	}
	return await(agent), await(client)
}

func localTTY(t *testing.T) (*os.File, *os.File) {
	t.Helper()
	master, slave, err := pty.Open()
	if err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Dup(int(master.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	master.Close()
	master = os.NewFile(uintptr(fd), "test-terminal")
	t.Cleanup(func() { master.Close(); slave.Close() })
	if err := pty.Setsize(slave, &pty.Winsize{Rows: 24, Cols: 80}); err != nil {
		t.Fatal(err)
	}
	return master, slave
}

func expectTTY(t *testing.T, master *os.File, expected string) []byte {
	t.Helper()
	if err := master.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	var output []byte
	buffer := make([]byte, 4096)
	for !bytes.Contains(output, []byte(expected)) {
		n, err := master.Read(buffer)
		output = append(output, buffer[:n]...)
		if err != nil {
			t.Fatalf("terminal did not produce %q: %v (got %q)", expected, err, output)
		}
		if len(output) > 1024*1024 {
			t.Fatal("unexpected excessive terminal output")
		}
	}
	return output
}

func TestInteractiveProgramResizeCtrlCAndRestore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("remote agent refuses root")
	}
	t.Setenv("TERM", "xterm-256color")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	logs := &safeLog{}
	agent, client := connectedTerminals(t, ctx, log.New(logs, "", 0))
	master, slave := localTTY(t)
	before, err := term.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	agentDone, clientDone := make(chan error, 1), make(chan error, 1)
	var workers sync.WaitGroup
	workers.Add(2)
	t.Cleanup(func() { cancel(); workers.Wait() })
	go func() {
		defer workers.Done()
		agentDone <- terminal.Serve(ctx, agent.terminal, terminal.Program{Path: "/bin/bash", Args: []string{"--noprofile", "--norc", "-i"}})
	}()
	go func() { defer workers.Done(); clientDone <- terminal.Client(ctx, client.terminal, slave, slave) }()
	if _, err := io.WriteString(master, "printf '\\nTERMINAL_SECRET_✓\\n'; stty size\n"); err != nil {
		t.Fatal(err)
	}
	output := expectTTY(t, master, "24 80")
	if !bytes.Contains(output, []byte("\r\nTERMINAL_SECRET_✓\r\n")) {
		t.Fatal("Unicode terminal output was not preserved")
	}
	if err := pty.Setsize(slave, &pty.Winsize{Rows: 36, Cols: 110}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(os.Getpid(), syscall.SIGWINCH); err != nil {
		t.Fatal(err)
	}
	// Redraw is a protocol round trip ordered before the next input chunk.
	if _, err := master.Write([]byte{0x02, 'r'}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(master, "stty size\n"); err != nil {
		t.Fatal(err)
	}
	expectTTY(t, master, "36 110")
	if _, err := io.WriteString(master, "/bin/sh -c 'printf \"\\nSLEEP_STARTED\\n\"; sleep 30'\n"); err != nil {
		t.Fatal(err)
	}
	expectTTY(t, master, "\r\nSLEEP_STARTED\r\n")
	if _, err := master.Write([]byte{3}); err != nil {
		t.Fatal(err)
	}
	expectTTY(t, master, "$ ")
	if _, err := io.WriteString(master, "printf '\\nAFTER_INTERRUPT\\n'; exit 17\n"); err != nil {
		t.Fatal(err)
	}
	expectTTY(t, master, "\r\nAFTER_INTERRUPT")
	for _, done := range []<-chan error{clientDone, agentDone} {
		select {
		case err := <-done:
			var exit *terminal.ExitError
			if !errors.As(err, &exit) || exit.Code != 17 {
				t.Fatalf("wrong remote exit status: %v", err)
			}
		case <-ctx.Done():
			t.Fatal("terminal did not exit")
		}
	}
	after, err := term.GetState(int(slave.Fd()))
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("local terminal mode was not restored")
	}
	if logs.contains("TERMINAL_SECRET") || logs.contains("AFTER_INTERRUPT") {
		t.Fatal("terminal contents leaked into diagnostics")
	}
}

func TestTerminalRestoredOnConnectionLoss(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("remote agent refuses root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	agent, client := connectedTerminals(t, ctx, log.New(io.Discard, "", 0))
	master, slave := localTTY(t)
	before, err := term.GetState(int(slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	agentDone, clientDone := make(chan error, 1), make(chan error, 1)
	var workers sync.WaitGroup
	workers.Add(2)
	t.Cleanup(func() { cancel(); workers.Wait() })
	go func() {
		defer workers.Done()
		agentDone <- terminal.Serve(ctx, agent.terminal, terminal.Program{Path: "/bin/sh", Args: []string{"-c", "printf '\\033[>4;2m\\033[?1003;1006hREADY_FOR_LOSS'; sleep 30"}})
	}()
	go func() { defer workers.Done(); clientDone <- terminal.Client(ctx, client.terminal, slave, slave) }()
	expectTTY(t, master, "READY_FOR_LOSS")
	client.terminal.Close()
	agent.terminal.Close()
	for _, done := range []<-chan error{clientDone, agentDone} {
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("lost channel was not reported")
			}
		case <-ctx.Done():
			t.Fatal("connection loss left terminal stuck")
		}
	}
	after, err := term.GetState(int(slave.Fd()))
	if err != nil || !reflect.DeepEqual(before, after) {
		t.Fatal("terminal not restored after connection loss")
	}
	expectTTY(t, master, "\x1b[>4;0m\x1b[?1003l\x1b[?1006l")
}

func TestTerminalOutputBackpressurePreservesBytes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("remote agent refuses root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	agent, client := connectedTerminals(t, ctx, log.New(io.Discard, "", 0))
	master, slave := localTTY(t)
	agentDone, clientDone := make(chan error, 1), make(chan error, 1)
	var workers sync.WaitGroup
	workers.Add(2)
	t.Cleanup(func() { cancel(); workers.Wait() })
	go func() {
		defer workers.Done()
		agentDone <- terminal.Serve(ctx, agent.terminal, terminal.Program{Path: "/bin/sh", Args: []string{"-c", "dd if=/dev/zero bs=16384 count=64 2>/dev/null"}})
	}()
	go func() { defer workers.Done(); clientDone <- terminal.Client(ctx, client.terminal, slave, slave) }()
	if err := master.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	buffer := make([]byte, 4096)
	remaining := 1024 * 1024
	for remaining > 0 {
		n, err := master.Read(buffer)
		if err != nil {
			t.Fatal(err)
		}
		for _, value := range buffer[:n] {
			if value != 0 {
				t.Fatal("terminal bytes were changed")
			}
		}
		remaining -= n
		// Intentionally make stdout slower than the sender to fill transport
		// buffers; terminal output must pause rather than discard any bytes.
		time.Sleep(time.Millisecond)
	}
	if remaining != 0 {
		t.Fatal("unexpected extra output")
	}
	for _, done := range []<-chan error{clientDone, agentDone} {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal("output drain or exit handshake stalled")
		}
	}
}
