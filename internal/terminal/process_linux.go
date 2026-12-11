//go:build linux

package terminal

import (
	"golang.org/x/sys/unix"
	"net"
	"os"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
)

func sessionProcesses(session int) []int {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return []int{session}
	}
	var result []int
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		data, err := os.ReadFile(filepath.Join("/proc", entry.Name(), "stat"))
		if err != nil {
			continue
		}
		end := strings.LastIndexByte(string(data), ')')
		if end == -1 {
			continue
		}
		fields := strings.Fields(string(data)[end+1:])
		if len(fields) < 4 || fields[0] == "Z" {
			continue
		}
		sid, err := strconv.Atoi(fields[3])
		if err == nil && sid == session {
			result = append(result, pid)
		}
	}
	return result
}

func loginShell(account *user.User) string {
	data, err := os.ReadFile("/etc/passwd")
	if err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			fields := strings.Split(line, ":")
			if len(fields) == 7 && fields[0] == account.Username && fields[2] == account.Uid && filepath.IsAbs(fields[6]) {
				return fields[6]
			}
		}
	}
	return "/bin/sh"
}

func reparentedProcessAlive(pid int) bool {
	data, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	end := strings.LastIndexByte(string(data), ')')
	fields := strings.Fields(string(data)[end+1:])
	return len(fields) > 0 && fields[0] != "Z"
}

func sameUser(conn *net.UnixConn) bool {
	raw, err := conn.SyscallConn()
	if err != nil {
		return false
	}
	match := false
	err = raw.Control(func(fd uintptr) {
		cred, err := unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
		match = err == nil && cred.Uid == uint32(os.Geteuid())
	})
	return err == nil && match
}
