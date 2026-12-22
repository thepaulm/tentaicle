package terminal

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/creack/pty"
	"golang.org/x/sys/unix"
)

const defaultPath = "/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin:/opt/homebrew/bin"

type Program struct {
	Path string
	Args []string
	Dir  string
	// AllowExec lets authorized clients run arbitrary commands (tentaicle exec).
	AllowExec bool
}
type Start struct {
	Size     Size   `json:"size"`
	Term     string `json:"term"`
	Lang     string `json:"lang,omitempty"`
	Action   string `json:"action,omitempty"`
	Target   string `json:"target,omitempty"`
	Name     string `json:"name,omitempty"`
	Takeover bool   `json:"takeover,omitempty"`
	Key      string `json:"resume_key,omitempty"`
	Offset   uint64 `json:"offset,omitempty"`
	Command  string `json:"command,omitempty"`
	id       string
}

type Session struct {
	PTY  *os.File
	cmd  *exec.Cmd
	done chan struct{}
	code int
	once sync.Once
}

func (program Program) Validate() error {
	if os.Geteuid() == 0 {
		return errors.New("run the remote agent as your regular user, not root")
	}
	if program.Path == "" {
		if len(program.Args) != 0 {
			return errors.New("program arguments require --program")
		}
		return nil
	}
	_, err := resolveProgram(program.Path)
	return err
}

func resolveProgram(name string) (string, error) {
	if filepath.IsAbs(name) {
		info, err := os.Stat(name)
		if err != nil || info.IsDir() || info.Mode().Perm()&0111 == 0 {
			return "", errors.New("configured program is not executable")
		}
		return name, nil
	}
	if strings.ContainsRune(name, filepath.Separator) {
		return "", errors.New("use an absolute program path or an executable name")
	}
	for _, dir := range filepath.SplitList(defaultPath) {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err == nil && !info.IsDir() && info.Mode().Perm()&0111 != 0 {
			return path, nil
		}
	}
	return "", errors.New("configured program not found in the standard executable path")
}

func validateStart(start Start) error {
	if start.Size.Rows == 0 || start.Size.Cols == 0 || len(start.Term) == 0 || len(start.Term) > 128 || len(start.Lang) > 128 {
		return errors.New("invalid terminal start parameters")
	}
	for _, value := range []string{start.Term, start.Lang} {
		for _, r := range value {
			if r < 32 || r == 127 || r == '=' {
				return errors.New("invalid terminal environment value")
			}
		}
	}
	return nil
}

func environment(account *user.User, start Start) ([]string, error) {
	if err := validateStart(start); err != nil {
		return nil, err
	}
	if start.id == "" {
		start.id = "connection"
	}
	env := []string{"HOME=" + account.HomeDir, "USER=" + account.Username, "LOGNAME=" + account.Username, "PATH=" + defaultPath,
		"SHELL=" + loginShell(account), "TERM=" + start.Term, "TENTAICLE_SESSION=" + start.id}
	if start.Lang != "" {
		env = append(env, "LANG="+start.Lang)
	}
	return env, nil
}

func Launch(program Program, start Start) (*Session, error) {
	if err := program.Validate(); err != nil {
		return nil, err
	}
	account, err := user.Current()
	if err != nil {
		return nil, fmt.Errorf("look up account: %w", err)
	}
	if program.Path == "" {
		program.Path = loginShell(account)
		program.Args = []string{"-l"}
	}
	path, err := resolveProgram(program.Path)
	if err != nil {
		return nil, err
	}
	env, err := environment(account, start)
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(path, program.Args...)
	cmd.Dir = program.Dir
	if cmd.Dir == "" {
		cmd.Dir = account.HomeDir
	}
	cmd.Env = append(env, "PWD="+cmd.Dir)
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: start.Size.Rows, Cols: start.Size.Cols})
	if err != nil {
		return nil, fmt.Errorf("start configured program in PTY: %w", err)
	}
	// Rewrap a nonblocking descriptor so Go's poller can interrupt reads/writes
	// on Close. Later ioctls use SyscallConn, never File.Fd (which can block it).
	fd, err := unix.Dup(int(master.Fd()))
	if err == nil {
		err = unix.SetNonblock(fd, true)
	}
	master.Close()
	if err != nil {
		if fd >= 0 {
			unix.Close(fd)
		}
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		cmd.Wait()
		return nil, err
	}
	session := &Session{PTY: os.NewFile(uintptr(fd), "tentaicle-pty"), cmd: cmd, done: make(chan struct{})}
	go func() {
		err := cmd.Wait()
		if err != nil {
			session.code = 1
			var exit *exec.ExitError
			if errors.As(err, &exit) {
				session.code = exit.ExitCode()
				if status, ok := exit.Sys().(syscall.WaitStatus); ok && status.Signaled() {
					session.code = 128 + int(status.Signal())
				}
			}
		}
		close(session.done)
	}()
	return session, nil
}

func (s *Session) Resize(size Size) error {
	if size.Rows == 0 || size.Cols == 0 {
		return errors.New("invalid terminal dimensions")
	}
	raw, err := s.PTY.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	err = raw.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: size.Rows, Col: size.Cols})
	})
	if err != nil {
		return err
	}
	return ioctlErr
}

func (s *Session) Done() <-chan struct{} { return s.done }
func (s *Session) ExitCode() int         { <-s.done; return s.code }

func (s *Session) Close() {
	s.once.Do(func() {
		s.stopProcesses(true)
		<-s.done
	})
}

// Finish terminates jobs left after the main program exits, while keeping the
// PTY open long enough for the output reader to drain every remaining byte.
func (s *Session) Finish() { s.stopProcesses(false) }

func (s *Session) stopProcesses(closePTY bool) {
	// Snapshot the terminal's processes before killing its shell. Jobs may
	// have their own foreground/background process groups.
	processes := sessionProcesses(s.cmd.Process.Pid)
	for _, pid := range processes {
		syscall.Kill(pid, syscall.SIGTERM)
	}
	syscall.Kill(-s.cmd.Process.Pid, syscall.SIGTERM)
	if closePTY {
		s.PTY.Close()
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		remaining := sessionProcesses(s.cmd.Process.Pid)
		trackedAlive := false
		for _, pid := range processes {
			if pid != s.cmd.Process.Pid && syscall.Kill(pid, 0) == nil {
				// On Linux, sessionProcesses excludes zombies. On Darwin
				// keep tracking children that were reparented after SIGTERM.
				if reparentedProcessAlive(pid) {
					trackedAlive = true
				}
			}
		}
		if len(remaining) == 0 && !trackedAlive {
			select {
			case <-s.done:
				return
			default:
			}
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			for _, pid := range append(processes, remaining...) {
				syscall.Kill(pid, syscall.SIGKILL)
			}
			syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
			return
		}
	}
}
