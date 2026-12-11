package terminal

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLocalAndRemoteSessionTakeover(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	host := NewHost(ctx, Program{Path: "/bin/sh"})
	defer host.Close()
	dir := t.TempDir()
	endpoint, err := ListenLocal(ctx, dir, host, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()
	local, closer, err := DialLocal(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer closer.Close()
	start := Start{Action: "new", Name: "work", Term: "xterm", Size: Size{Rows: 24, Cols: 80}}
	kind, _, err := request(ctx, local, start)
	if err != nil || kind != frameReady {
		t.Fatalf("create session: %d, %v", kind, err)
	}
	if err := send(ctx, local, frameInput, []byte("export TEST_SESSION=kept; printf '\\nLOCAL_READY\\n'\n")); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, ctx, local, []byte("\r\nLOCAL_READY\r\n"))
	if err := os.Remove(filepath.Join(dir, socketName)); err != nil {
		t.Fatal(err)
	}
	var list Wire
	for list == nil && ctx.Err() == nil {
		list, closer, err = DialLocal(ctx, dir)
		if err != nil {
			time.Sleep(20 * time.Millisecond)
		}
	}
	if list == nil {
		t.Fatal("local socket was not recreated")
	}
	defer closer.Close()
	sessions, err := RequestSessions(ctx, list, Start{Action: "list"})
	if err != nil || len(sessions) != 1 || sessions[0].State != "attached locally" {
		t.Fatalf("local session inventory: %+v, %v", sessions, err)
	}
	remote, done, stop := startRemoteTest(ctx, host, "desktop")
	defer stop()
	start.Action, start.Name, start.Target = "attach", "", "work"
	if _, _, err := request(ctx, remote, start); err == nil || !bytes.Contains([]byte(err.Error()), []byte("already attached")) {
		t.Fatalf("unexpected attachment result: %v", err)
	}
	<-done
	remote, done, stop = startRemoteTest(ctx, host, "desktop")
	defer stop()
	start.Takeover = true
	// The old local client acknowledges takeover while the new client waits.
	localResult := make(chan error, 1)
	go func() {
		for {
			kind, data, err := receive(ctx, local)
			if err == nil && kind == frameOutput {
				continue
			}
			if err == nil && (kind != frameError || string(data) != errTakenOver.Error()) {
				err = errors.New("old client did not receive takeover notice")
			}
			if err == nil {
				err = acknowledgeRequest(ctx, local)
			}
			localResult <- err
			return
		}
	}()

	kind, _, err = request(ctx, remote, start)
	if err != nil || kind != frameReady {
		t.Fatalf("takeover: %d, %v", kind, err)
	}
	if err := <-localResult; err != nil {
		t.Fatal(err)
	}
	if err := send(ctx, remote, frameInput, []byte("printf '\\nVALUE:%s\\n' \"$TEST_SESSION\"; exit\n")); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, ctx, remote, []byte("\r\nVALUE:kept\r\n"))
	for {
		kind, _, err := receive(ctx, remote)
		if err != nil {
			t.Fatal(err)
		}
		if kind == frameExit {
			break
		}
	}
	if err := send(ctx, remote, frameExitAck, nil); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestRemoteResumeKeepsAppliedInputAndFiltersReplay(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	host := NewHost(ctx, Program{Path: "/bin/sh"})
	defer host.Close()
	remote, done, stop := startRemoteTest(ctx, host, "desktop")
	defer stop()
	start := Start{Action: "new", Name: "work", Term: "xterm", Size: Size{Rows: 24, Cols: 80}, Key: "ABCDEFGHIJKLMNOPQRSTUVWXYZ"}
	kind, ready, err := request(ctx, remote, start)
	if err != nil || kind != frameReady || len(ready) != counterSize {
		t.Fatalf("start: %d, %x, %v", kind, ready, err)
	}
	// Apply input, then lose the transport before consuming its acknowledgment.
	command := []byte("X=one; printf '\\033]52;c;ZXZpbA==\\007\\r\\nRESUMED\\n'\n")
	if err := send(ctx, remote, frameSequencedInput, append(encodeCounter(1), command...)); err != nil {
		t.Fatal(err)
	}
	// Wait until the first input has been written to the PTY.
	host.mu.Lock()
	run := host.find("work")
	host.mu.Unlock()
	for {
		run.mu.Lock()
		snapshot, _ := run.history.snapshot()
		run.mu.Unlock()
		if bytes.Contains(snapshot, []byte("\r\nRESUMED\r\n")) {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("first command did not run")
		case <-time.After(time.Millisecond):
		}
	}
	stop()
	<-done
	start.Action, start.Name = "resume", ""
	intruder, intruderDone, intruderStop := startRemoteTest(ctx, host, "different-device")
	defer intruderStop()
	if _, _, err := request(ctx, intruder, start); err == nil {
		t.Fatal("another device resumed the attachment")
	}
	<-intruderDone
	remote, done, stop = startRemoteTest(ctx, host, "desktop")
	defer stop()
	kind, ready, err = request(ctx, remote, start)
	if err != nil || kind != frameReady || len(ready) != counterSize || binary.BigEndian.Uint64(ready) != 1 {
		t.Fatalf("resume: %d, %x, %v", kind, ready, err)
	}
	output := expectOutput(t, ctx, remote, []byte("\r\nRESUMED\r\n"))
	if bytes.Contains(output, []byte("\x1b]52")) {
		t.Fatal("clipboard command survived replay")
	}
	if err := send(ctx, remote, frameSequencedInput, append(encodeCounter(1), []byte("X=duplicate\n")...)); err != nil {
		t.Fatal(err)
	}
	if err := send(ctx, remote, frameSequencedInput, append(encodeCounter(2), []byte("printf '\\nVALUE:%s\\n' \"$X\"\n")...)); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, ctx, remote, []byte("\r\nVALUE:one\r\n"))
	stop()
	<-done
}

func startRemoteTest(ctx context.Context, host *Host, device string) (Wire, <-chan error, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	in, out := make(chan []byte, 8), make(chan []byte, 8)
	done := make(chan error, 1)
	go func() { done <- host.AttachDevice(ctx, memoryWire{incoming: in, outgoing: out}, device) }()
	return memoryWire{incoming: out, outgoing: in}, done, cancel
}

func expectOutput(t *testing.T, ctx context.Context, wire Wire, expected []byte) []byte {
	t.Helper()
	var output []byte
	for !bytes.Contains(output, expected) {
		kind, data, err := receive(ctx, wire)
		if err != nil {
			t.Fatalf("waiting for %q after receiving %q: %v", expected, output, err)
		}
		switch kind {
		case frameOutput:
			output = append(output, data...)
		case frameOffsetOutput:
			output = append(output, data[counterSize:]...)
		case frameInputAck:
		default:
			t.Fatalf("unexpected frame %d after receiving %q", kind, output)
		}
	}
	return output
}

func TestReconnectWireResendsOnlyUnacknowledgedInput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	original, stop := context.WithCancel(ctx)
	frames, replies := make(chan []byte, 8), make(chan []byte, 8)
	replacement := RemoteConnection{Context: ctx, Wire: memoryWire{incoming: replies, outgoing: frames}}
	w := &reconnectWire{current: RemoteConnection{Context: original, Wire: memoryWire{incoming: make(chan []byte), outgoing: make(chan []byte, 8)}}, ready: true, online: true,
		changed: make(chan struct{}), key: "ABCDEFGHIJKLMNOPQRSTUVWXYZ", size: Size{Rows: 24, Cols: 80}, offset: 123,
		dial: func(context.Context) (RemoteConnection, error) { return replacement, nil }}
	for _, input := range []string{"first", "second"} {
		if err := send(ctx, w, frameInput, []byte(input)); err != nil {
			t.Fatal(err)
		}
	}
	stop()
	done := make(chan error, 1)
	go func() { _, err := w.Receive(ctx); done <- err }()
	server := memoryWire{incoming: frames, outgoing: replies}
	kind, data, err := receive(ctx, server)
	if err != nil {
		t.Fatal(err)
	}
	var start Start
	if kind != frameStart || json.Unmarshal(data, &start) != nil || start.Offset != 123 || start.Key != w.key {
		t.Fatalf("unexpected resume request: %s", data)
	}
	if err := send(ctx, server, frameReady, encodeCounter(1)); err != nil {
		t.Fatal(err)
	}
	kind, data, err = receive(ctx, server)
	if err != nil || kind != frameSequencedInput || len(data) != counterSize+6 || binary.BigEndian.Uint64(data) != 2 || string(data[counterSize:]) != "second" {
		t.Fatalf("unexpected resend: kind=%d, %x (%v)", kind, data, err)
	}
	kind, _, err = receive(ctx, server)
	if err != nil || kind != frameResize {
		t.Fatalf("expected size synchronization: %v", err)
	}
	if err := send(ctx, server, frameOutput, []byte("connected")); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
