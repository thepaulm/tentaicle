//go:build darwin

package terminal

import (
	"context"
	"golang.org/x/sys/unix"
	"net"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Darwin has no /proc. Capture the live descendant tree without using ps's
// opaque kernel-session pointer, which can be hidden from unprivileged users.
func sessionProcesses(root int) []int {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "/bin/ps", "-axo", "pid=,ppid=,uid=").Output()
	if err != nil {
		return []int{root}
	}
	type process struct{ pid, parent int }
	var processes []process
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 3 {
			continue
		}
		pid, e1 := strconv.Atoi(fields[0])
		parent, e2 := strconv.Atoi(fields[1])
		uid, e3 := strconv.Atoi(fields[2])
		if e1 == nil && e2 == nil && e3 == nil && uid == os.Geteuid() {
			processes = append(processes, process{pid, parent})
		}
	}
	owned := map[int]bool{root: true}
	for changed := true; changed; {
		changed = false
		for _, p := range processes {
			if !owned[p.pid] && owned[p.parent] {
				owned[p.pid] = true
				changed = true
			}
		}
	}
	var result []int
	for _, p := range processes {
		if owned[p.pid] {
			result = append(result, p.pid)
		}
	}
	return result
}

func reparentedProcessAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

func loginShell(account *user.User) string {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, "/usr/bin/dscl", ".", "-read", "/Users/"+account.Username, "UserShell").Output()
	fields := strings.Fields(string(data))
	if err == nil && len(fields) == 2 && fields[0] == "UserShell:" && filepath.IsAbs(fields[1]) {
		return fields[1]
	}
	return "/bin/sh"
}

func sameUser(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	match := false
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
		match = err == nil && cred.Uid == uint32(os.Geteuid())
	})
	return err == nil && match
}
