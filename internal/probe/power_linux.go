package probe

import (
	"context"
	"os"
	"time"

	"github.com/godbus/dbus/v5"
)

func inhibitSleep(ctx context.Context) (func(), error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var fd dbus.UnixFD
	err = conn.Object("org.freedesktop.login1", "/org/freedesktop/login1").
		CallWithContext(ctx, "org.freedesktop.login1.Manager.Inhibit", 0, "sleep", "Tentaicle", "Keep the terminal agent available", "block").Store(&fd)
	if err != nil {
		conn.Close()
		return nil, err
	}
	lock := os.NewFile(uintptr(fd), "logind sleep inhibitor")
	return func() { lock.Close(); conn.Close() }, nil
}

func logoutKillsProcesses(ctx context.Context) (bool, error) {
	conn, err := dbus.ConnectSystemBus()
	if err != nil {
		return false, err
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	var property dbus.Variant
	err = conn.Object("org.freedesktop.login1", "/org/freedesktop/login1").
		CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, "org.freedesktop.login1.Manager", "KillUserProcesses").Store(&property)
	enabled, _ := property.Value().(bool)
	return enabled, err
}
