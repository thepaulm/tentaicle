//go:build linux

package terminal

import (
	"bufio"
	"strconv"
	"strings"
	"testing"
	"time"
)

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
	if reparentedProcessAlive(child) {
		t.Fatal("foreground/background child survived cleanup")
	}
	select {
	case <-readDone:
	case <-time.After(time.Second):
		t.Fatal("PTY close did not interrupt read")
	}
}
