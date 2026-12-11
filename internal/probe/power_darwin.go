package probe

import (
	"context"
	"os"
	"os/exec"
	"strconv"
)

func inhibitSleep(ctx context.Context) (func(), error) {
	cmd := exec.CommandContext(ctx, "/usr/bin/caffeinate", "-i", "-w", strconv.Itoa(os.Getpid()))
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	done := make(chan struct{})
	go func() { defer close(done); _ = cmd.Wait() }()
	return func() { _ = cmd.Process.Kill(); <-done }, nil
}

func logoutKillsProcesses(context.Context) (bool, error) { return false, nil }
