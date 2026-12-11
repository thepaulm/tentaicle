package auth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"time"
)

func storeAccessEvent(ctx context.Context, q queryer, event, user, device, agent string) error {
	_, err := q.ExecContext(ctx, "INSERT INTO access_events(time,event,user_id,device_id,agent_id) VALUES(?,?,?,?,?)", time.Now().Unix(), event, user, device, agent)
	return err
}

func (s *Store) Ready(ctx context.Context) error {
	return s.db.PingContext(ctx)
}

var backupName = regexp.MustCompile(`^registry-\d{4}-\d{2}-\d{2}\.sqlite$`)

func (s *Store) DailyBackup(ctx context.Context, dir string, date time.Time) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return fmt.Errorf("backup directory must be private")
	}
	if _, err := s.db.ExecContext(ctx, "DELETE FROM access_events WHERE time < ?", date.AddDate(0, 0, -30).Unix()); err != nil {
		return err
	}
	target := filepath.Join(dir, "registry-"+date.UTC().Format("2006-01-02")+".sqlite")
	if _, err := os.Lstat(target); os.IsNotExist(err) {
		if err := s.backup(ctx, dir, target); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var backups []string
	for _, entry := range entries {
		if entry.Type().IsRegular() && backupName.MatchString(entry.Name()) {
			backups = append(backups, entry.Name())
		}
	}
	sort.Strings(backups)
	for _, name := range backups[:max(0, len(backups)-7)] {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) backup(ctx context.Context, dir, target string) error {
	f, err := os.CreateTemp(dir, ".backup-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := f.Close(); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", f.Name()); err != nil {
		return fmt.Errorf("create SQLite backup: %w", err)
	}
	snapshot, err := os.Open(f.Name())
	if err != nil {
		return err
	}
	syncErr := snapshot.Sync()
	closeErr := snapshot.Close()
	if syncErr != nil {
		return syncErr
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Link(f.Name(), target); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	folder, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer folder.Close()
	return folder.Sync()
}
