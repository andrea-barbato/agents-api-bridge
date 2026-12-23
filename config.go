package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
)

// Config is <dir>/config.json (mode 600: it holds the token). dir is the state folder, not stored.
type Config struct {
	MaxProcesses int    `json:"max_processes,omitempty"`
	IdleMinutes  int    `json:"idle_minutes,omitempty"`
	Listen       string `json:"listen"`                // host:port of the HTTP API
	Token        string `json:"token"`                 // shared secret: Authorization: Bearer TOKEN
	Session      string `json:"session"`               // Claude Code session id the API talks to
	Cwd          string `json:"cwd"`                   // the agent's folder: its CLAUDE.md, its settings, our hooks
	Client       string `json:"client"`                // default app name shown to the model
	Agent        string `json:"agent,omitempty"`       // "" or "claude" (hooks in a tmux session), "codex" or "agy" (run by the service)
	Model        string `json:"model,omitempty"`       // --model when wake starts the session
	ClaudeHome   string `json:"claude_home,omitempty"` // Claude Code's config folder, "" = CLAUDE_CONFIG_DIR or ~/.claude
	dir          string
}

const defaultListen = "127.0.0.1:8790"

func defaultDir() string {
	if state := os.Getenv("XDG_STATE_HOME"); state != "" {
		return filepath.Join(state, "claude-app-bridge")
	}
	return filepath.Join(homeDir(), ".local", "state", "claude-app-bridge")
}

// homeDir is the user's home folder (tests point it elsewhere).
var homeDir = func() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return "."
	}
	return home
}

func loadConfig(dir string) (Config, error) {
	config := Config{dir: dir}
	data, err := os.ReadFile(filepath.Join(dir, "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return config, errorf("no configuration in %s: run setup first", dir)
	}
	if err != nil {
		return config, err
	}
	if err := json.Unmarshal(data, &config); err != nil {
		return config, errorf("%s/config.json is not valid JSON", dir)
	}
	config.dir = dir
	return config, nil
}

func (c Config) save() error {
	if _, err := privateDir(c.dir); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(c, "", "  ")
	return writeFileAtomic(filepath.Join(c.dir, "config.json"), append(data, '\n'), 0o600)
}

func (c Config) mediaDir() string { return filepath.Join(c.dir, "media") }

func privateDir(path string) (string, error) {
	if err := os.MkdirAll(path, 0o700); err != nil {
		return "", err
	}
	return path, os.Chmod(path, 0o700)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	temp := path + ".tmp"
	if err := os.WriteFile(temp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(temp, mode); err != nil {
		return err
	}
	return os.Rename(temp, path)
}

// userError is a message for the user (bad input, missing setup), not a failure of the program.
type userError struct{ msg string }

func (e *userError) Error() string { return e.msg }

func errorf(format string, args ...any) error { return &userError{sprintf(format, args...)} }

func isUserError(err error) bool {
	var u *userError
	return errors.As(err, &u)
}

func randomHex(n int) string {
	raw := make([]byte, n)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	return hex.EncodeToString(raw)
}

func newUUID() string {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	raw[6] = raw[6]&0x0f | 0x40 // version 4
	raw[8] = raw[8]&0x3f | 0x80 // RFC 4122 variant
	h := hex.EncodeToString(raw)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// normalUUID accepts a UUID with or without dashes or braces and returns it lowercase with dashes.
func normalUUID(value string) (string, bool) {
	s := strings.ReplaceAll(strings.Trim(strings.TrimSpace(value), "{}"), "-", "")
	if len(s) != 32 {
		return "", false
	}
	raw, err := hex.DecodeString(s)
	if err != nil {
		return "", false
	}
	h := hex.EncodeToString(raw)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], true
}

// driven: the service itself runs the agent (no hooks, no tmux).
func (c Config) driven() bool { return c.Agent == "codex" || c.Agent == "agy" }
