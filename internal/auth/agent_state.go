package auth

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

type SavedAgent struct {
	Name string
	Dir  string
}

// SavedAgents finds enrolled identities in the default state tree.
func SavedAgents() ([]SavedAgent, error) {
	base, err := DefaultStateDir()
	if err != nil {
		return nil, err
	}
	named := filepath.Join(base, "agents")
	dirs := []string{base}
	for _, parent := range []string{base, named} {
		entries, err := os.ReadDir(parent)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("list agent state directories in %s: %w", parent, err)
		}
		for _, entry := range entries {
			dir := filepath.Join(parent, entry.Name())
			if entry.IsDir() && dir != named {
				dirs = append(dirs, dir)
			}
		}
	}
	var agents []SavedAgent
	for _, dir := range dirs {
		saved, err := LoadState(dir, "agent")
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("read agent identity in %s: %w", dir, err)
		}
		if saved.ID != "" && validName(saved.Name) {
			agents = append(agents, SavedAgent{Name: saved.Name, Dir: dir})
		}
	}
	return agents, nil
}

// DefaultAgentStateDir selects a named agent identity while retaining existing
// enrollments created before named directories were the default.
func DefaultAgentStateDir(name string) (string, error) {
	base, err := DefaultStateDir()
	if err != nil {
		return "", err
	}
	agents := filepath.Join(base, "agents")
	if name != "" {
		if !validName(name) {
			return "", errors.New(identityNameRequirements)
		}
		dir := filepath.Join(agents, agentDirectoryName(name))
		if _, err := os.Stat(statePath(dir, "agent")); !errors.Is(err, os.ErrNotExist) {
			return dir, nil
		}
		for _, previous := range []string{base, filepath.Join(base, name)} {
			if saved, err := LoadState(previous, "agent"); err == nil && saved.Name == name {
				return previous, nil
			}
		}
		return dir, nil
	}

	var savedDirs []string
	if _, err := os.Stat(statePath(base, "agent")); err == nil {
		savedDirs = append(savedDirs, base)
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("find saved agent identity: %w", err)
	}
	entries, err := os.ReadDir(agents)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("list named agent identities: %w", err)
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(agents, entry.Name())
		if _, err := os.Stat(statePath(dir, "agent")); err == nil {
			savedDirs = append(savedDirs, dir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("find saved agent identity: %w", err)
		}
	}
	switch len(savedDirs) {
	case 0:
		return filepath.Join(agents, agentDirectoryName(SafeDeviceName())), nil
	case 1:
		return savedDirs[0], nil
	default:
		return "", errors.New("multiple saved agents; specify --name")
	}
}

func agentDirectoryName(name string) string {
	var dir strings.Builder
	for _, char := range name {
		// Preserve case distinctions on case-insensitive filesystems.
		if char >= 'A' && char <= 'Z' {
			dir.WriteByte('~')
			char += 'a' - 'A'
		}
		dir.WriteRune(char)
	}
	return dir.String()
}
