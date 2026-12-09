package probe

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"os"
	"reflect"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/thepaulm/tentaicle/internal/terminal"
	"golang.org/x/term"
)

type hostAttachment struct {
	master, slave         *os.File
	agent, client         peerChannel
	agentDone, clientDone <-chan error
}

func attachHost(t *testing.T, ctx context.Context, host *terminal.Host) hostAttachment {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	agent, client := connectedTerminals(t, ctx, log.New(io.Discard, "", 0))
	master, slave := localTTY(t)
	agentDone, clientDone := make(chan error, 1), make(chan error, 1)
	var workers sync.WaitGroup
	workers.Add(2)
	t.Cleanup(func() { cancel(); workers.Wait() })
	go func() { defer workers.Done(); agentDone <- host.Attach(ctx, agent.terminal) }()
	go func() { defer workers.Done(); clientDone <- terminal.Client(ctx, client.terminal, slave, slave) }()
	return hostAttachment{master, slave, agent, client, agentDone, clientDone}
}

func (a hostAttachment) wait(t *testing.T, ctx context.Context, code int) {
	t.Helper()
	for _, done := range []<-chan error{a.clientDone, a.agentDone} {
		select {
		case err := <-done:
			if code == 0 && err != nil {
				t.Fatal(err)
			}
			if code > 0 {
				var exit *terminal.ExitError
				if !errors.As(err, &exit) || exit.Code != code {
					t.Fatalf("wrong exit: %v", err)
				}
			}
			if code < 0 && err == nil {
				t.Fatal("lost connection not reported")
			}
		case <-ctx.Done():
			t.Fatal("attachment did not finish")
		}
	}
}

func TestDetachAndNetworkLossPreserveShell(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("agent refuses root")
	}
	t.Setenv("TERM", "xterm-256color")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	host := terminal.NewHost(ctx, terminal.Program{Path: "/bin/bash", Args: []string{"--noprofile", "--norc", "-i"}})
	defer host.Close()
	first := attachHost(t, ctx, host)
	// Wait for the command output before detaching, so shell setup is complete.
	if _, err := io.WriteString(first.master, "export TENTAICLE_PERSIST=kept; cd /tmp; sleep 300 & TENTAICLE_JOB=$!; printf '\\n\\033[2K\\033[32mREPLAY_COLOR\\033[0m\\nFIRST_PID:%s\\nFIRST_DONE\\n' \"$$\"\n"); err != nil {
		t.Fatal(err)
	}
	output := expectTTY(t, first.master, "\r\nFIRST_DONE\r\n")
	pid := regexp.MustCompile(`FIRST_PID:([0-9]+)`).FindSubmatch(output)
	if len(pid) != 2 {
		t.Fatalf("missing shell pid: %q", output)
	}
	if _, err := first.master.Write([]byte{0x02, 'd'}); err != nil {
		t.Fatal(err)
	}
	first.wait(t, ctx, 0)
	state, err := term.GetState(int(first.slave.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	// Verify raw mode has ended by comparing to a fresh local TTY.
	_, fresh := localTTY(t)
	want, err := term.GetState(int(fresh.Fd()))
	if err != nil || !reflect.DeepEqual(state, want) {
		t.Fatal("detach did not restore local terminal")
	}
	second := attachHost(t, ctx, host)
	if _, err := io.WriteString(second.master, "printf '\\nSECOND_PID:%s\\nSTATE:%s\\nDIR:%s\\n' \"$$\" \"$TENTAICLE_PERSIST\" \"$PWD\"; kill -0 \"$TENTAICLE_JOB\" && printf 'JOB_ALIVE\\n'; printf 'SECOND_DONE\\n'\n"); err != nil {
		t.Fatal(err)
	}
	output = expectTTY(t, second.master, "\r\nSECOND_DONE\r\n")
	cleared := bytes.Index(output, []byte("\x1b[0m\x1b[H\x1b[2J"))
	replayed := bytes.Index(output, []byte("\x1b[2K\x1b[32mREPLAY_COLOR\x1b[0m"))
	if cleared < 0 || replayed <= cleared {
		t.Fatal("reattachment did not replay display controls on a clean screen")
	}
	if !bytes.Contains(output, append([]byte("SECOND_PID:"), pid[1]...)) || !bytes.Contains(output, []byte("STATE:kept\r\n")) || !bytes.Contains(output, []byte("DIR:/tmp\r\n")) || !bytes.Contains(output, []byte("\r\nJOB_ALIVE\r\n")) {
		t.Fatalf("shell state did not survive detach: %q", output)
	}
	second.agent.terminal.Close()
	second.client.terminal.Close()
	second.wait(t, ctx, -1)
	third := attachHost(t, ctx, host)
	if _, err := io.WriteString(third.master, "printf '\\nTHIRD_PID:%s\\nSTATE:%s\\nTHIRD_DONE\\n' \"$$\" \"$TENTAICLE_PERSIST\"\n"); err != nil {
		t.Fatal(err)
	}
	output = expectTTY(t, third.master, "\r\nTHIRD_DONE\r\n")
	if !bytes.Contains(output, append([]byte("THIRD_PID:"), pid[1]...)) || !bytes.Contains(output, []byte("STATE:kept\r\n")) {
		t.Fatal("shell was replaced after network loss")
	}
	if _, err := io.WriteString(third.master, "exit 17\n"); err != nil {
		t.Fatal(err)
	}
	third.wait(t, ctx, 17)
	fourth := attachHost(t, ctx, host)
	if _, err := io.WriteString(fourth.master, "printf '\\nFRESH_PID:%s\\nSTATE:%s\\nFRESH_DONE\\n' \"$$\" \"$TENTAICLE_PERSIST\"; exit\n"); err != nil {
		t.Fatal(err)
	}
	output = expectTTY(t, fourth.master, "\r\nFRESH_DONE\r\n")
	if bytes.Contains(output, []byte("FRESH_PID:"+string(pid[1])+"\r\n")) || !bytes.Contains(output, []byte("STATE:\r\n")) {
		t.Fatal("explicit Bash exit did not start a fresh program next time")
	}
	fourth.wait(t, ctx, 0)
}
