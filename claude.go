package main

// Where the Claude Code session runs (its process, tmux pane, status), and the keys that start it or
// type /clear into it. Claude Code writes ~/.claude/sessions/<pid>.json for each interactive process.

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/andrea-barbato/agents-api-bridge/internal/claudecmd"
)

func claudeHomeDir(home string) string {
	if home != "" {
		return home
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" {
		return dir
	}
	return filepath.Join(homeDir(), ".claude")
}

// process is ~/.claude/sessions/<pid>.json of a running interactive Claude Code.
type process struct {
	PID       int64  `json:"pid"`
	SessionID string `json:"sessionId"`
	Kind      string `json:"kind"`
	Status    string `json:"status"`
	Tmux      string `json:"tmux"` // session:@window.%pane
	ProcStart string `json:"procStart"`
}

// busy: working, or waiting in a dialog. An empty status (older Claude Code) counts as idle.
func (p *process) busy() bool { return p.Status != "" && p.Status != "idle" }

// pane is the tmux pane id (%N), "" outside tmux.
func (p *process) pane() string {
	parts := strings.Split(p.Tmux, ".")
	if pane := parts[len(parts)-1]; strings.HasPrefix(pane, "%") {
		return pane
	}
	return ""
}

func (p *process) tmuxSession() string { return strings.SplitN(p.Tmux, ":", 2)[0] }

// procRoot is /proc on Linux; where it is missing (macOS) liveness falls back to kill(pid, 0).
var procRoot = "/proc"

// alive also guards against a reused PID on Linux (process start time).
func alive(p *process) bool {
	if p.PID <= 0 {
		return false
	}
	data, err := os.ReadFile(procRoot + "/" + strconv.FormatInt(p.PID, 10) + "/stat")
	if err == nil {
		text := string(data)
		fields := strings.Fields(text[strings.LastIndex(text, ")")+1:])
		return len(fields) > 19 && fields[19] == p.ProcStart
	}
	if _, statErr := os.Stat(procRoot); statErr == nil {
		return false // /proc exists but not this pid
	}
	err = syscall.Kill(int(p.PID), 0)
	return err == nil || err == syscall.EPERM
}

func liveProcesses(home string) []*process {
	matches, _ := filepath.Glob(filepath.Join(claudeHomeDir(home), "sessions", "*.json"))
	sort.Strings(matches)
	var live []*process
	for _, path := range matches {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		p := &process{}
		if json.Unmarshal(data, p) == nil && p.Kind == "interactive" && aliveFn(p) {
			live = append(live, p)
		}
	}
	return live
}

// liveSession is the running interactive Claude Code process of this session, or nil.
func liveSession(session, home string) *process {
	for _, p := range liveProcesses(home) {
		if p.SessionID == session {
			return p
		}
	}
	return nil
}

// Test seams.
var (
	liveSessionFn = liveSession
	aliveFn       = alive
	sleepFn       = time.Sleep
)

// hasTranscript: the session already exists (claude --resume), not only its id (claude --session-id).
func hasTranscript(session, home string) bool {
	matches, _ := filepath.Glob(filepath.Join(claudeHomeDir(home), "projects", "*", session+".jsonl"))
	return len(matches) > 0
}

type runResult struct {
	code   int
	stdout string
}

func run(timeout time.Duration, argv ...string) runResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	var out bytes.Buffer
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Stdout = &out
	err := cmd.Run()
	code := 0
	if err != nil {
		code = -1
		if exit, ok := err.(*exec.ExitError); ok {
			code = exit.ExitCode()
		}
	}
	return runResult{code, out.String()}
}

func shortRun(argv ...string) runResult { return run(15*time.Second, argv...) }

func which(name string, fallbacks ...string) string {
	if path, err := exec.LookPath(name); err == nil {
		return path
	}
	for _, path := range fallbacks {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			return path
		}
	}
	return ""
}

var findTmux = func() string {
	return which("tmux", "/usr/bin/tmux", "/opt/homebrew/bin/tmux", "/usr/local/bin/tmux")
}

var findClaude = func(home string) string {
	return which("claude", filepath.Join(homeDir(), ".local", "bin", "claude"),
		filepath.Join(claudeHomeDir(home), "local", "claude"), "/opt/homebrew/bin/claude", "/usr/local/bin/claude")
}

// --- tmux ---

var typeIntoPane = func(pane, text string) bool {
	tmux := findTmux()
	// -l: literal text, never read as key names; Enter is a separate key press.
	if shortRun(tmux, "send-keys", "-t", pane, "-l", text).code != 0 {
		return false
	}
	sleepFn(300 * time.Millisecond)
	return shortRun(tmux, "send-keys", "-t", pane, "Enter").code == 0
}

var paneScreen = func(pane string) string {
	return shortRun(findTmux(), "capture-pane", "-p", "-t", pane).stdout
}

var paneKeys = func(pane string, keys ...string) bool {
	return shortRun(append([]string{findTmux(), "send-keys", "-t", pane}, keys...)...).code == 0
}

// confirmPrompts: Claude Code asks before a switch that re-reads the conversation; the answer is the first
// option («Yes, switch»), which is what was asked for.
var confirmPrompts = []string{"Switch model?", "Change effort level?"}

var ruleLine = regexp.MustCompile(`^[\s─━═▔▁╌┄┈╍-]{8,}$`)

// resultLine: what Claude Code printed for a typed command (the last "⎿" line, else the last new line).
func resultLine(before, after string) string {
	seen := map[string]bool{}
	for _, line := range strings.Split(before, "\n") {
		seen[strings.TrimSpace(line)] = true
	}
	last := ""
	for _, line := range strings.Split(after, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || seen[trimmed] || ruleLine.MatchString(line) {
			continue
		}
		if strings.HasPrefix(trimmed, "⎿") {
			return strings.TrimSpace(strings.TrimPrefix(trimmed, "⎿"))
		}
		if !strings.HasPrefix(trimmed, "❯") && !strings.HasPrefix(trimmed, ">") {
			last = trimmed
		}
	}
	return last
}

// typeCommand types one of Claude Code's own commands (/clear, /model, /effort) into the session's idle
// tmux pane and answers its confirmation. before runs once the session is known to be idle.
func typeCommand(config Config, session, command string, before func() error) (string, int) {
	p := liveSessionFn(session, config.ClaudeHome)
	if p == nil {
		return "the session is not open", http.StatusConflict
	}
	pane := p.pane()
	if pane == "" || findTmux() == "" {
		return "the session is not in tmux: type " + command + " in its terminal", http.StatusConflict
	}
	screen := paneScreen(pane)
	if p.busy() || inDialog(screen) {
		return "busy", http.StatusConflict
	}
	if before != nil {
		if err := before(); err != nil {
			return "database", http.StatusInternalServerError
		}
	}
	if !typeIntoPane(pane, command) {
		return "cannot type into tmux pane " + pane, http.StatusInternalServerError
	}
	after := screen
	for i := 0; i < 16; i++ {
		sleepFn(250 * time.Millisecond)
		after = paneScreen(pane)
		confirmed := false
		for _, prompt := range confirmPrompts {
			if strings.Contains(after, prompt) && paneKeys(pane, "1") {
				confirmed = true
			}
		}
		if confirmed {
			sleepFn(500 * time.Millisecond)
			after = paneScreen(pane)
			break
		}
	}
	if line := resultLine(screen, after); line != "" {
		return line, http.StatusOK
	}
	return command + " sent", http.StatusOK
}

var dialogHint = regexp.MustCompile(`(?i)esc to cancel|enter to confirm|enter to select|do you want to proceed`)

// inDialog: a permission or choice dialog waits at the bottom of the screen; typing would answer it.
func inDialog(screen string) bool {
	lines := strings.Split(strings.TrimRight(screen, "\n "), "\n")
	if len(lines) > 16 {
		lines = lines[len(lines)-16:]
	}
	return dialogHint.MatchString(strings.Join(lines, "\n"))
}

// wake starts the session in tmux (next to other Claude sessions, else in a detached tmux session
// «claude-app»), --session-id the first time and --resume after. Its hooks serve it from the first turn.
func wake(config Config, session string) string {
	if session == "" {
		return "no session configured: run setup"
	}
	if liveSessionFn(session, config.ClaudeHome) != nil {
		return "already open: it picks the messages up at the end of its current turn"
	}
	command, err := claudecmd.Selected(homeDir(), findClaude(config.ClaudeHome))
	if err != nil {
		return "cannot start the session: selected Claude subscription unavailable; check agents-api-bridge subscription"
	}
	tmux := findTmux()
	if tmux == "" {
		return "cannot start the session: tmux is missing"
	}
	target := ""
	for _, p := range liveProcesses(config.ClaudeHome) {
		if s := p.tmuxSession(); s != "" {
			target = s
			break
		}
	}
	if target == "" {
		target = "claude-app"
		if shortRun(tmux, "has-session", "-t", target).code != 0 {
			shortRun(tmux, "new-session", "-d", "-s", target)
		}
	}
	args := append(append([]string{}, command...), "--session-id", session)
	if hasTranscript(session, config.ClaudeHome) {
		args = append(append([]string{}, command...), "--resume", session)
	}
	if model := orDefault(readOnlyMeta(config.dir, "model"), config.Model); model != "" { // the last POST /model wins
		args = append(args, "--model", model)
	}
	name := windowName(filepath.Base(config.Cwd))
	argv := append([]string{tmux, "new-window", "-d", "-t", target + ":", "-n", name, "-c", config.Cwd}, args...)
	if shortRun(argv...).code != 0 {
		return "could not start the session in tmux"
	}
	return "started in tmux (session «" + target + "», window «" + name + "»): it listens in a moment"
}

// windowName: letters, digits, - and _ of the folder name, at most 20 characters.
func windowName(folder string) string {
	var b strings.Builder
	for _, r := range folder {
		if (r == '-' || r == '_' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') && b.Len() < 20 {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "agent"
	}
	return b.String()
}

func orDefault(value, fallback string) string {
	if value != "" {
		return value
	}
	return fallback
}
