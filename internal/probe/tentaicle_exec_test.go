package probe

import (
	"context"
	"io"
	"log"
	"testing"

	"github.com/thepaulm/tentaicle/internal/terminal"
)

func TestExecExitCode(t *testing.T) {
	logger := log.New(io.Discard, "", 0)
	for _, tc := range []struct {
		command string
		err     error
		want    int
	}{
		{"exec", nil, 0},
		{"exec", &terminal.ExitError{Code: 7}, 7},
		{"exec", context.Canceled, 1},
		{"connect", context.Canceled, 0},
	} {
		if got := tentaicleExitCode(tc.command, tc.err, logger); got != tc.want {
			t.Errorf("%s with %v returned %d, want %d", tc.command, tc.err, got, tc.want)
		}
	}
}
