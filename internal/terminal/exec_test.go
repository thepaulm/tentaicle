package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestExecPassesBytesUntouched(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	host := NewHost(ctx, Program{AllowExec: true})
	defer host.Close()
	remote, done, stop := startRemoteTest(ctx, host, "")
	defer stop()
	// Every byte value, including Ctrl-B, CR and NUL, must round-trip.
	input := make([]byte, 0, 3*256)
	for i := 0; i < 3; i++ {
		for b := 0; b < 256; b++ {
			input = append(input, byte(b))
		}
	}
	var stdout, stderr bytes.Buffer
	code, err := RunExec(ctx, remote, Start{Command: "cat; echo err >&2; exit 7"}, iotest.DataErrReader(bytes.NewReader(input)), &stdout, &stderr)
	if err != nil {
		t.Fatal(err)
	}
	if code != 7 || !bytes.Equal(stdout.Bytes(), input) || stderr.String() != "err\n" {
		t.Fatalf("code %d, stdout %d bytes, stderr %q", code, stdout.Len(), stderr.String())
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestExecReportsStdinReadFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := memoryWire{incoming: make(chan []byte, 1), outgoing: make(chan []byte, 3)}
	peer := memoryWire{incoming: client.outgoing, outgoing: client.incoming}
	if err := send(ctx, peer, frameReady, nil); err != nil {
		t.Fatal(err)
	}
	broken := errors.New("stdin read failure")
	input := io.MultiReader(strings.NewReader("partial"), iotest.ErrReader(broken))
	_, err := RunExec(ctx, client, Start{Command: "cat"}, input, io.Discard, io.Discard)
	if !errors.Is(err, broken) {
		t.Fatalf("expected stdin read failure, got %v", err)
	}
	if kind, _, err := receive(ctx, peer); err != nil || kind != frameStart {
		t.Fatalf("expected start frame, got %d, %v", kind, err)
	}
	if kind, data, err := receive(ctx, peer); err != nil || kind != frameInput || string(data) != "partial" {
		t.Fatalf("expected partial input, got frame %d, %q, %v", kind, data, err)
	}
	select {
	case frame := <-peer.incoming:
		t.Fatalf("unexpected frame after stdin failure: %x", frame)
	default:
	}
}

func TestExecReportsConnectionLossBeforeExit(t *testing.T) {
	deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	ctx, disconnect := context.WithCancelCause(deadline)
	defer disconnect(nil)
	client := memoryWire{incoming: make(chan []byte, 1), outgoing: make(chan []byte, 2)}
	peer := memoryWire{incoming: client.outgoing, outgoing: client.incoming}
	if err := send(ctx, peer, frameReady, nil); err != nil {
		t.Fatal(err)
	}
	dropped := errors.New("connection dropped")
	go func() {
		for {
			kind, _, err := receive(ctx, peer)
			if err != nil {
				return
			}
			if kind == frameInputClose {
				disconnect(dropped)
				return
			}
		}
	}()
	_, err := RunExec(ctx, client, Start{Command: "true"}, strings.NewReader(""), io.Discard, io.Discard)
	if !errors.Is(err, dropped) {
		t.Fatalf("expected connection failure before exit, got %v", err)
	}
}

func TestExecRequiresAgentOptIn(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	host := NewHost(ctx, Program{})
	defer host.Close()
	remote, _, stop := startRemoteTest(ctx, host, "")
	defer stop()
	_, err := RunExec(ctx, remote, Start{Command: "true"}, strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "--allow-exec") {
		t.Fatalf("expected opt-in error, got %v", err)
	}
}
