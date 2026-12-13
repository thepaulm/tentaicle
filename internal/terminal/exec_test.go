package terminal

import (
	"bytes"
	"context"
	"strings"
	"testing"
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
	code, err := RunExec(ctx, remote, Start{Command: "cat; echo err >&2; exit 7"}, bytes.NewReader(input), &stdout, &stderr)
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
