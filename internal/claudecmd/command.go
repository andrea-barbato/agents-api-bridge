// Package claudecmd selects registered claude-account subscriptions without
// reading their tokens or executing shell startup files. Kept identical in
// agent-telegram-bridge and claude-app-bridge; selection is shared per host.
package claudecmd

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
)

var namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)

func launcher(home string) string {
	if path, err := exec.LookPath("claude-account"); err == nil {
		if absolute, err := filepath.Abs(path); err == nil {
			return absolute
		}
	}
	path := filepath.Join(home, ".local", "bin", "claude-account")
	if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() && info.Mode().Perm()&0o111 != 0 {
		return path
	}
	return ""
}

func validName(name string) bool {
	// These are subcommands in the account launcher, never inference accounts.
	return namePattern.MatchString(name) && name != "add" && name != "list"
}

// List calls the launcher's public list command, which returns names only.
// Never expose raw stdout/stderr on error to Telegram or an API response.
func List(home string) ([]string, error) {
	path := launcher(home)
	if path == "" {
		return nil, errors.New("claude-account not found")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	data, err := exec.CommandContext(ctx, path, "list").Output()
	if err != nil {
		return nil, errors.New("cannot list claude-account subscriptions")
	}
	names := []string{}
	for _, line := range strings.Split(string(data), "\n") {
		name := strings.TrimSpace(line)
		if name == "" {
			continue
		}
		if !validName(name) {
			return nil, errors.New("invalid claude-account list response")
		}
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names, nil
}

// Empty name uses the normal Claude login. Missing selected accounts fail closed.
func Resolve(name, home, base string) ([]string, error) {
	if name == "" {
		if base == "" {
			return nil, errors.New("claude not found")
		}
		return []string{base}, nil
	}
	if !validName(name) {
		return nil, errors.New("invalid Claude subscription name")
	}
	names, err := List(home)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(names, name) {
		return nil, errors.New("Claude subscription not registered on this computer")
	}
	return []string{launcher(home), name}, nil
}

func selectionPath(home string) string {
	return filepath.Join(home, ".config", "claude-subscriptions", "selected")
}

func Current(home string) (string, error) {
	path := selectionPath(home)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil || !info.Mode().IsRegular() {
		return "", errors.New("cannot read Claude subscription selection")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", errors.New("cannot read Claude subscription selection")
	}
	name := strings.TrimSpace(string(data))
	if name != "" && !validName(name) {
		return "", errors.New("invalid Claude subscription selection")
	}
	return name, nil
}

func Selected(home, base string) ([]string, error) {
	name, err := Current(home)
	if err != nil {
		return nil, err
	}
	return Resolve(name, home, base)
}

func Select(name, home, base string) error {
	if _, err := Resolve(name, home, base); err != nil {
		return err
	}
	path := selectionPath(home)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return errors.New("cannot save Claude subscription selection")
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() || info.Mode().Perm()&0o077 != 0 {
		return errors.New("Claude subscription selection directory must have permissions 700")
	}
	file, err := os.CreateTemp(dir, ".selected-")
	if err != nil {
		return errors.New("cannot save Claude subscription selection")
	}
	defer os.Remove(file.Name())
	_, err = file.WriteString(name + "\n")
	closeErr := file.Close()
	if err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(file.Name(), path)
	}
	if err != nil {
		return errors.New("cannot save Claude subscription selection")
	}
	return nil
}
