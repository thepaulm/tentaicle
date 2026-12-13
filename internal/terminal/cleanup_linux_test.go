//go:build linux

package terminal

import (
	"bufio"
	"context"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestExecDisconnectKillsChildHoldingOutputOpen(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	host := NewHost(ctx, Program{AllowExec: true})
	defer host.Close()
	remote, done, disconnect := startRemoteTest(ctx, host, "")
	defer disconnect()

	command := `exec /bin/sh -c 'trap "" TERM; sleep 20 & printf "%s\n" "$!"; wait'`
	kind, _, err := request(ctx, remote, Start{Action: "exec", Command: command})
	if err != nil || kind != frameReady {
		t.Fatalf("exec start: frame %d, %v", kind, err)
	}
	kind, payload, err := receive(ctx, remote)
	if err != nil || kind != frameOutput {
		t.Fatalf("exec child pid: frame %d, %v", kind, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(payload)))
	if err != nil || pid <= 1 {
		t.Fatalf("invalid exec child pid: %q", payload)
	}
	t.Cleanup(func() {
		if reparentedProcessAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})

	disconnect()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("exec handler stayed blocked after disconnect")
	}
	deadline := time.Now().Add(time.Second)
	for reparentedProcessAlive(pid) {
		if time.Now().After(deadline) {
			t.Fatal("exec child survived disconnect")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestCloseKillsForegroundJobAndUnblocksPTY(t *testing.T) {
	// Bash job control puts the child in a different process group. Both
	// processes ignore graceful termination so the five-second kill is needed.
	script := `trap '' HUP TERM; /bin/sh -c 'trap "" HUP TERM; echo CHILD:$$; while :; do sleep 60; done' & wait`
	session := testProgram(t, Program{Path: "/bin/bash", Args: []string{"--noprofile", "--norc", "-m", "-c", script}})
	if err := session.PTY.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(session.PTY).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	child, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "CHILD:")))
	if err != nil {
		t.Fatalf("missing child pid: %q", line)
	}
	if err := session.PTY.SetReadDeadline(time.Time{}); err != nil {
		t.Fatal(err)
	}
	readDone := make(chan struct{})
	go func() { defer close(readDone); var data [1]byte; session.PTY.Read(data[:]) }()
	start := time.Now()
	session.Close()
	if time.Since(start) > 7*time.Second {
		t.Fatal("cleanup exceeded grace window")
	}
	// SIGKILL delivery is asynchronous. Allow the child to leave the process
	// table or become a zombie after Close has signaled it.
	deadline := time.Now().Add(time.Second)
	for reparentedProcessAlive(child) {
		if time.Now().After(deadline) {
			t.Fatal("foreground/background child survived cleanup")
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-readDone:
	case <-time.After(time.Second):
		t.Fatal("PTY close did not interrupt read")
	}
}
