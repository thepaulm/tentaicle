package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func testProgram(t *testing.T, program Program) *Session {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("the agent intentionally refuses root execution")
	}
	session, err := Launch(program, Start{Size: Size{Rows: 24, Cols: 80}, Term: "xterm-256color", Lang: "C.UTF-8"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(session.Close)
	return session
}

func readSession(t *testing.T, session *Session) []byte {
	t.Helper()
	if err := session.PTY.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(session.PTY)
	if err != nil && !strings.Contains(err.Error(), "input/output error") {
		t.Fatal(err)
	}
	return data
}

func TestProgramArgumentsAreLiteralAndExitStatus(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "must-not-exist")
	literal := "$(touch " + marker + "); literal argument"
	session := testProgram(t, Program{Path: "printf", Args: []string{"%s", literal}})
	if got := readSession(t, session); string(got) != literal {
		t.Fatalf("argument was reinterpreted: %q", got)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("argument executed as a shell command")
	}
	if code := session.ExitCode(); code != 0 {
		t.Fatalf("exit code %d", code)
	}
}

func TestSessionEnvironmentPTYAndHome(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "must-not-leak")
	t.Setenv("DISPLAY", "must-not-leak")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "must-not-leak")
	account, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	script := `test -t 0 && test -t 1 && test -t 2 || exit 90; printf '%s\n' "$TERM" "$SSH_AUTH_SOCK" "$DISPLAY" "$DBUS_SESSION_BUS_ADDRESS" "$TENTAICLE_SESSION"; pwd; exit 17`
	session := testProgram(t, Program{Path: "/bin/sh", Args: []string{"-c", script}})
	output := readSession(t, session)
	if bytes.Contains(output, []byte("must-not-leak")) || !bytes.Contains(output, []byte(account.HomeDir)) || !bytes.Contains(output, []byte("xterm-256color")) {
		t.Fatalf("wrong session environment: %q", output)
	}
	if code := session.ExitCode(); code != 17 {
		t.Fatalf("exit status %d", code)
	}
}

func TestSessionStartsInProgramDirectory(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	session := testProgram(t, Program{Path: "/bin/sh", Args: []string{"-c", `pwd; printf '%s\n' "$PWD"`}, Dir: dir})
	want := strings.Join([]string{dir, dir}, "\r\n")
	if got := strings.TrimSpace(string(readSession(t, session))); got != want {
		t.Fatalf("session working directory and PWD = %q, want %q", got, want)
	}
}

func TestInvalidStartDoesNotLaunchProgram(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "must-not-exist")
	_, err := Launch(Program{Path: "/bin/sh", Args: []string{"-c", "touch " + marker}}, Start{Size: Size{}, Term: "xterm"})
	if err == nil {
		t.Fatal("accepted invalid terminal dimensions")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("program started before validation")
	}
}

type memoryWire struct{ incoming, outgoing chan []byte }

func (wire memoryWire) Send(ctx context.Context, data []byte) error {
	select {
	case wire.outgoing <- append([]byte(nil), data...):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (wire memoryWire) Receive(ctx context.Context) ([]byte, error) {
	select {
	case data := <-wire.incoming:
		return data, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestFirstFrameCannotExecuteProgram(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	input := make(chan []byte, 1)
	input <- []byte{frameVersion, frameInput, 'x'}
	marker := filepath.Join(t.TempDir(), "must-not-exist")
	err := Serve(ctx, memoryWire{incoming: input, outgoing: make(chan []byte, 1)}, Program{Path: "/bin/sh", Args: []string{"-c", "touch " + marker}})
	if err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("did not reject input before start")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("program started from invalid first frame")
	}
}
