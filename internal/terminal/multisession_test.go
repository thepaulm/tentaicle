package terminal

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestForegroundAgentFixture(t *testing.T) {
	if filepath.Base(os.Args[0]) != "codex" {
		return
	}
	fmt.Print("\nFOREGROUND_READY\n")
	time.Sleep(60 * time.Second)
}

func TestSessionListReportsOnlyForegroundAgent(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	if runtime.GOOS != "linux" {
		t.Skip("fixture depends on Linux process names")
	}
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(executable)
	if err != nil {
		t.Fatal(err)
	}
	codex := filepath.Join(t.TempDir(), "codex")
	if err := os.WriteFile(codex, binary, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	host := NewHost(ctx, Program{Path: "/bin/bash", Args: []string{"--noprofile", "--norc", "-i"}})
	defer host.Close()
	remote, _, stop := startRemoteTest(ctx, host, "desktop")
	defer stop()
	start := Start{Term: "xterm", Size: Size{Rows: 24, Cols: 80}}
	if kind, _, err := request(ctx, remote, start); err != nil || kind != frameReady {
		t.Fatalf("create default session: %d, %v", kind, err)
	}
	list := func() SessionInfo {
		t.Helper()
		wire, done, stop := startRemoteTest(ctx, host, "desktop")
		defer stop()
		sessions, err := RequestSessions(ctx, wire, Start{Action: "list"})
		if err != nil || len(sessions) != 1 || !sessions[0].Default {
			t.Fatalf("default session list: %+v, %v", sessions, err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		return sessions[0]
	}

	quoted := "'" + strings.ReplaceAll(codex, "'", "'\\''") + "'"
	command := quoted + " -test.run=^TestForegroundAgentFixture$"
	background := command + " >/dev/null & printf '\\nBACKGROUND_READY\\n'\n"
	if err := send(ctx, remote, frameInput, []byte(background)); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, ctx, remote, []byte("\r\nBACKGROUND_READY\r\n"))
	if session := list(); session.AgentType != "" {
		t.Fatalf("background agent appeared in the session list: %+v", session)
	}
	if err := send(ctx, remote, frameInput, []byte(command+"\n")); err != nil {
		t.Fatal(err)
	}
	expectOutput(t, ctx, remote, []byte("\r\nFOREGROUND_READY\r\n"))
	for {
		if session := list(); session.AgentType == "codex" {
			break
		}
		select {
		case <-time.After(20 * time.Millisecond):
		case <-ctx.Done():
			t.Fatal("foreground Codex was absent from the session list")
		}
	}
	if session := host.Sessions()[0]; session.AgentType != "" {
		t.Fatalf("agent type leaked into coordinator inventory: %+v", session)
	}
}

func TestLocalAgentCommandsUseSeparateNamedSessions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	host := NewHost(ctx, Program{Path: "/bin/sh", Args: []string{"-c", "printf '\\nDEFAULT_READY\\n'; cat"}})
	defer host.Close()
	dir := t.TempDir()
	endpoint, err := ListenLocal(ctx, dir, host, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer endpoint.Close()

	start := Start{Action: "new-agent", Name: "claude", Command: "printf '\\nCLAUDE_READY\\n'; cat",
		Term: "xterm", Size: Size{Rows: 24, Cols: 80}}
	remote, done, stop := startRemoteTest(ctx, host, "desktop")
	defer stop()
	if _, _, err := request(ctx, remote, start); err == nil || !strings.Contains(err.Error(), "requires a local connection") {
		t.Fatalf("remote program selection: %v", err)
	}
	<-done
	if len(host.Sessions()) != 0 {
		t.Fatal("remote program selection created a session")
	}

	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	for _, session := range []struct{ name, marker string }{{"claude", "CLAUDE_READY"}, {"codex", "CODEX_READY"}} {
		local, closer, err := DialLocal(ctx, dir)
		if err != nil {
			t.Fatal(err)
		}
		defer closer.Close()
		start.Name = session.name
		start.Command = "printf '\\n" + session.marker + "\\n'; cat"
		if err := startClient(ctx, local, start); err != nil {
			t.Fatalf("create %s: %v", session.name, err)
		}
		expectOutput(t, ctx, local, []byte("\r\n"+session.marker+"\r\n"))
	}

	sessions := host.Sessions()
	if len(sessions) != 2 || sessions[0].Name != "claude" || sessions[1].Name != "codex" {
		t.Fatalf("named session inventory: %+v", sessions)
	}
	remoteDefault, _, stopDefault := startRemoteTest(ctx, host, "desktop")
	defer stopDefault()
	if err := startClient(ctx, remoteDefault, Start{Term: start.Term, Size: start.Size}); err != nil {
		t.Fatalf("create default session: %v", err)
	}
	expectOutput(t, ctx, remoteDefault, []byte("\r\nDEFAULT_READY\r\n"))
}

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
