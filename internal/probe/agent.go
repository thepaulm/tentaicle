package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/thepaulm/tentaicle/internal/auth"
	"github.com/thepaulm/tentaicle/internal/terminal"
	"golang.org/x/sys/unix"
)

const readyEnv = "TENTAICLE_AGENT_READY_FD"

type agentLock struct {
	file *os.File
	dir  string
}

func lockAgent(dir string) (*agentLock, error) {
	fd, err := unix.Open(filepath.Join(dir, "run.lock"), unix.O_RDWR|unix.O_CREAT|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "agent lock")
	if err := unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB); err != nil {
		file.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errors.New("agent is already running or enrolling")
		}
		return nil, err
	}
	_ = os.Remove(filepath.Join(dir, "inhibiting"))
	if err := writeAgentMarker(dir, "agent.pid", []byte(strconv.Itoa(os.Getpid())+"\n")); err != nil {
		file.Close()
		return nil, err
	}
	return &agentLock{file: file, dir: dir}, nil
}

func writeAgentMarker(dir, name string, data []byte) error {
	file, err := os.CreateTemp(dir, ".agent-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := file.Close(); err != nil {
		return err
	}
	if writeErr != nil {
		return writeErr
	}
	return os.Rename(file.Name(), filepath.Join(dir, name))
}

func (l *agentLock) Close() {
	if l.file == nil {
		return
	}
	_ = os.Remove(filepath.Join(l.dir, "agent.pid"))
	l.file.Close()
	l.file = nil
}

type localAgent struct {
	auth.SavedAgent
	running bool
}

func localAgents(ctx context.Context) ([]localAgent, error) {
	agents, err := auth.SavedAgents()
	if err != nil {
		return nil, err
	}
	result := make([]localAgent, 0, len(agents))
	for _, agent := range agents {
		dialCtx, cancel := context.WithTimeout(ctx, time.Second)
		_, closer, err := terminal.DialLocal(dialCtx, agent.Dir)
		cancel()
		switch {
		case err == nil:
			closer.Close()
		case errors.Is(err, os.ErrNotExist), errors.Is(err, unix.ECONNREFUSED):
		default:
			return nil, fmt.Errorf("check local agent %q: %w", agent.Name, err)
		}
		result = append(result, localAgent{SavedAgent: agent, running: err == nil})
	}
	return result, nil
}

func runningAgentStateDir(ctx context.Context) (string, error) {
	agents, err := localAgents(ctx)
	if err != nil {
		return "", err
	}
	var dir string
	for _, agent := range agents {
		if !agent.running {
			continue
		}
		if dir != "" {
			return "", errors.New("multiple local agents are running; use tentaicle show agents and specify --name or --state-dir")
		}
		dir = agent.Dir
	}
	if dir == "" {
		return "", errors.New("no local agent is running; start one with tentaicle agent start --name <machine>")
	}
	return dir, nil
}

func showAgents(ctx context.Context, out io.Writer, all bool) error {
	agents, err := localAgents(ctx)
	if err != nil {
		return err
	}
	running := make(map[string]bool, len(agents))
	for _, agent := range agents {
		if all || agent.running {
			running[agent.Name] = running[agent.Name] || agent.running
		}
	}
	if _, err := fmt.Fprintln(out, "AGENT\tSTATUS"); err != nil {
		return err
	}
	for _, name := range slices.Sorted(maps.Keys(running)) {
		status := "stopped"
		if running[name] {
			status = "running"
		}
		if _, err := fmt.Fprintf(out, "%s\t%s\n", name, status); err != nil {
			return err
		}
	}
	return nil
}

func agentStatus(ctx context.Context, dir string, stop bool) error {
	fd, err := unix.Open(filepath.Join(dir, "run.lock"), unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		fmt.Println("Agent is stopped")
		return nil
	}
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	err = unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB)
	if err == nil {
		fmt.Println("Agent is stopped")
		return nil
	}
	if !errors.Is(err, unix.EWOULDBLOCK) {
		return err
	}
	data, err := os.ReadFile(filepath.Join(dir, "agent.pid"))
	if err != nil {
		return fmt.Errorf("read running agent PID: %w", err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 1 {
		return errors.New("invalid agent PID")
	}
	if !stop {
		status := sleepStatus(dir)
		fmt.Printf("Agent running (PID %d), sleep inhibition %s\n", pid, status)
		return nil
	}
	requestCtx, cancelRequest := context.WithTimeout(ctx, 3*time.Second)
	wire, closer, err := terminal.DialLocal(requestCtx, dir)
	if err != nil {
		cancelRequest()
		return err
	}
	_, err = terminal.RequestSessions(requestCtx, wire, terminal.Start{Action: "stop"})
	closer.Close()
	cancelRequest()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		err := unix.Flock(fd, unix.LOCK_SH|unix.LOCK_NB)
		if err == nil {
			fmt.Println("Agent stopped")
			return nil
		}
		if !errors.Is(err, unix.EWOULDBLOCK) {
			return err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for agent shutdown: %w", ctx.Err())
		case <-ticker.C:
		}
	}
}

func startAgent(ctx context.Context, dir, origin, name, ca, logLevel string, relay, inhibit bool, program terminal.Program) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"agent", "run", "--state-dir", dir, "--registry", origin, "--name", name, "--log-level", logLevel}
	if ca != "" {
		args = append(args, "--registry-ca", ca)
	}
	args = append(args, "--relay-only="+strconv.FormatBool(relay), "--inhibit-sleep="+strconv.FormatBool(inhibit))
	if program.AllowExec {
		args = append(args, "--allow-exec")
	}
	if program.Path != "" {
		args = append(args, "--program", program.Path, "--")
		args = append(args, program.Args...)
	}
	read, write, err := os.Pipe()
	if err != nil {
		return err
	}
	defer read.Close()
	defer write.Close()
	cmd := exec.Command(executable, args...)
	cmd.Dir = program.Dir
	cmd.Env = append(cmd.Environ(), readyEnv+"=3")
	cmd.ExtraFiles = []*os.File{write}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	write.Close()
	result := make(chan error, 1)
	go func() {
		var ready [1]byte
		_, err := io.ReadFull(read, ready[:])
		result <- err
	}()
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case err = <-result:
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = errors.New("agent startup timed out")
	}
	if err != nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		go cmd.Wait()
		return fmt.Errorf("background agent did not start (check agent status and %s): %w", filepath.Join(dir, "agent.log"), err)
	}
	fmt.Printf("Agent started (PID %d)\n", cmd.Process.Pid)
	go cmd.Wait()
	return nil
}

// The background child inherits one startup pipe. Cache the file so it is
// opened and closed once, even if startup fails before the socket is ready.
var readiness = func() *os.File {
	if os.Getenv(readyEnv) != "3" {
		return nil
	}
	_ = os.Unsetenv(readyEnv)
	unix.CloseOnExec(3)
	return os.NewFile(3, "tentaicle startup pipe")
}()

func agentReadyFile() *os.File { return readiness }
func notifyAgentReady() {
	if readiness != nil {
		_, _ = readiness.Write([]byte{1})
		_ = readiness.Close()
	}
}

type agentLog struct {
	dir  string
	file *os.File
	size int64
}

func (l *agentLog) Write(data []byte) (int, error) {
	path := filepath.Join(l.dir, "agent.log")
	const maxLog = 512 * 1024
	if l.file == nil {
		fd, err := unix.Open(path, unix.O_CREAT|unix.O_WRONLY|unix.O_APPEND|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0600)
		if err != nil {
			return 0, err
		}
		l.file = os.NewFile(uintptr(fd), path)
		if err := l.file.Chmod(0600); err != nil {
			l.Close()
			return 0, err
		}
		info, err := l.file.Stat()
		if err != nil {
			l.Close()
			return 0, err
		}
		l.size = info.Size()
	}
	if l.size+int64(len(data)) > maxLog {
		l.Close()
		if err := os.Rename(path, path+".1"); err != nil {
			return 0, err
		}
		if len(data) > maxLog {
			data = data[:maxLog]
		}
		return l.Write(data)
	}
	n, err := l.file.Write(data)
	l.size += int64(n)
	return n, err
}

func (l *agentLog) Close() {
	if l.file != nil {
		l.file.Close()
		l.file = nil
	}
}

func sleepStatus(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "inhibiting"))
	if err != nil {
		return "inactive"
	}
	if strings.TrimSpace(string(data)) == "active" {
		return "active"
	}
	return "requested, unavailable"
}
