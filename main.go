// agents-api-bridge: your own apps talk to a running Claude Code session over a small HTTP API. The
// session gets each message through its hooks (no tool call, no polling by the model) and its final
// message goes back to the app as the reply.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

var version = "dev" // set at build time: -ldflags "-X main.version=..."

const usage = `agents-api-bridge ` + "%s" + `: an HTTP API from your apps to a Claude Code session

  setup --cwd DIR [--agent claude|codex|agy] [--session ID] [--model M] [--listen HOST:PORT] [--client NAME]
        [--rotate-token] [--no-service] [--max-processes N] [--idle-minutes N]
        write the configuration, install the hooks in DIR/.claude/settings.local.json (Claude Code; codex
        and agy need none: the service runs them), start the service; prints the token for the app
  session-key rotate|revoke UUID   replace or disable a managed session key locally
  status                 the session (open, listening, messages waiting) and the service
  wake                   start or resume the session in tmux
  subscription [claude ACCOUNT|--default]   list accounts or select one for new Claude launches in both bridges
  clear                  /clear in the session (empty context)
  model [MODEL] [--effort E]   /model and /effort in the idle session (after a clear: nothing to re-read)
  ask TEXT [--image F] [--timeout S]   send through the running API and print the reply
  serve                  the HTTP API (what the service runs)
  uninstall              remove the hooks and the service (the state folder stays)
  hook wait|reply        called by Claude Code
  version

  every command takes --dir DIR (default %s)
`

func main() { os.Exit(cli(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

// args: positional words and --name value / --flag options, in any order.
type args struct {
	words []string
	opts  map[string]string
}

var boolFlags = map[string]bool{"rotate-token": true, "no-service": true, "default": true}

func parseArgs(list []string) (args, error) {
	a := args{opts: map[string]string{}}
	for i := 0; i < len(list); i++ {
		item := list[i]
		if !strings.HasPrefix(item, "--") {
			a.words = append(a.words, item)
			continue
		}
		name, value, inline := strings.Cut(strings.TrimPrefix(item, "--"), "=")
		switch {
		case boolFlags[name]:
			a.opts[name] = "1"
		case inline:
			a.opts[name] = value
		case i+1 < len(list):
			i++
			a.opts[name] = list[i]
		default:
			return a, errorf("--%s needs a value", name)
		}
	}
	return a, nil
}

func cli(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(argv) == 0 || argv[0] == "help" || argv[0] == "--help" || argv[0] == "-h" {
		fmt.Fprintf(stdout, usage, version, defaultDir())
		return 0
	}
	a, err := parseArgs(argv[1:])
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	dir := a.opts["dir"]
	if dir == "" {
		dir = defaultDir()
	}
	if dir, err = filepath.Abs(dir); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if argv[0] == "hook" {
		return hookCommand(dir, a.words, stdin, stderr)
	}
	result, err := command(argv[0], a, dir)
	if err != nil {
		fmt.Fprintln(stderr, "agents-api-bridge: "+err.Error())
		if isUserError(err) {
			return 2
		}
		return 1
	}
	if result != nil {
		data, _ := json.MarshalIndent(result, "", "  ")
		fmt.Fprintln(stdout, string(data))
	}
	return 0
}

func command(name string, a args, dir string) (any, error) {
	switch name {
	case "version":
		return map[string]string{"version": version}, nil
	case "setup":
		return setup(a, dir)
	case "subscription":
		if a.opts["default"] != "" && !(len(a.words) == 1 && a.words[0] == "claude") {
			return nil, errorf("use subscription claude --default without an account name")
		}
		if len(a.words) == 1 && a.words[0] == "claude" && a.opts["default"] != "" {
			if err := selectSubscription("claude", "--default"); err != nil {
				return nil, err
			}
		} else if len(a.words) == 2 {
			if err := selectSubscription(a.words[0], a.words[1]); err != nil {
				return nil, err
			}
		} else if len(a.words) != 0 && !(len(a.words) == 1 && a.words[0] == "claude") {
			return nil, errorf("use subscription, subscription claude ACCOUNT or subscription claude --default")
		}
		return subscriptions()
	case "uninstall":
		config, err := loadConfig(dir)
		if err != nil {
			return nil, err
		}
		if err := editSettings(config, "", false); err != nil {
			return nil, err
		}
		removeService(dir)
		return map[string]string{"hooks": "removed from " + settingsPath(config.Cwd), "service": "removed", "state": dir}, nil
	}
	config, err := loadConfig(dir)
	if err != nil {
		return nil, err
	}
	switch name {
	case "serve":
		return nil, serve(config)
	case "ask":
		if len(a.words) != 1 {
			return nil, errorf("ask: one TEXT argument (quote it)")
		}
		timeout := 120.0
		if value := a.opts["timeout"]; value != "" {
			if timeout, err = strconv.ParseFloat(value, 64); err != nil {
				return nil, errorf("ask: bad --timeout")
			}
		}
		reply, err := ask(config, a.words[0], a.opts["image"], time.Duration(timeout*float64(time.Second)))
		if err != nil {
			return nil, err
		}
		fmt.Println(reply)
		return nil, nil
	}
	if config.driven() && (name == "status" || name == "wake" || name == "clear" || name == "model") {
		return viaService(config, name, a)
	}
	db, err := openStore(dir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	switch name {
	case "session-key":
		return sessionKeyCommand(db, a.words)
	case "status":
		return struct {
			state
			Listen  string `json:"listen"`
			Cwd     string `json:"cwd"`
			Service string `json:"service"`
		}{sessionState(config, db), config.Listen, config.Cwd, serviceState(dir)}, nil
	case "wake":
		return map[string]string{"result": wake(config, apiSession(config, db))}, nil
	case "model":
		if len(a.words) > 1 {
			return nil, errorf("model: one MODEL argument")
		}
		model := ""
		if len(a.words) == 1 {
			model = a.words[0]
		}
		result, code := switchModel(config, db, model, a.opts["effort"])
		if code >= 300 {
			return nil, errorf("%s", strings.TrimSpace(result["result"]+" "+result["model"]+" "+result["effort"]))
		}
		return result, nil
	case "clear":
		result, code := clearSession(config, db)
		if code >= 300 {
			return nil, errorf("%s", result)
		}
		return map[string]string{"result": result, "session": apiSession(config, db)}, nil
	}
	return nil, errorf("unknown command %q: agents-api-bridge help", name)
}

func setup(a args, dir string) (any, error) {
	config, err := loadConfig(dir)
	if err != nil && !isUserError(err) {
		return nil, err
	}
	config.dir = dir
	if cwd := a.opts["cwd"]; cwd != "" {
		config.Cwd = cwd
	}
	for name, target := range map[string]*int{"max-processes": &config.MaxProcesses, "idle-minutes": &config.IdleMinutes} {
		if raw, ok := a.opts[name]; ok {
			n, e := strconv.Atoi(raw)
			if e != nil || n < 1 || n > 100000 {
				return nil, errorf("setup: invalid --%s", name)
			}
			*target = n
		}
	}
	if config.Cwd == "" {
		return nil, errorf("setup: --cwd DIR is required the first time (the agent's folder)")
	}
	if config.Cwd, err = filepath.Abs(config.Cwd); err != nil {
		return nil, err
	}
	if info, err := os.Stat(config.Cwd); err != nil || !info.IsDir() {
		return nil, errorf("setup: %s is not a folder", config.Cwd)
	}
	db, err := openStore(dir)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	// The session that replaced the configured one after a /clear becomes the configured one.
	if live := getMeta(db, "session_live"); live != "" {
		config.Session = live
	}
	if value := a.opts["session"]; value != "" {
		session, ok := normalUUID(value)
		if !ok {
			return nil, errorf("setup: --session is not a UUID (a Claude Code session or a Codex thread id)")
		}
		config.Session = session
	}
	if config.Session == "" {
		config.Session = newUUID() // created by the first wake (claude --session-id)
	}
	if _, err := db.Exec("DELETE FROM meta WHERE key IN ('session_live', 'clear_pending')"); err != nil {
		return nil, err
	}
	if _, ok := a.opts["model"]; ok { // the model given to setup wins over the last POST /model
		db.Exec("DELETE FROM meta WHERE key='model'")
	}
	if config.Token == "" || a.opts["rotate-token"] != "" {
		config.Token = randomHex(16)
	}
	if agent, ok := a.opts["agent"]; ok {
		if agent != "claude" && agent != "codex" && agent != "agy" {
			return nil, errorf("setup: --agent claude, codex or agy")
		}
		config.Agent = ""
		if agent != "claude" {
			config.Agent = agent
		}
	}
	for key, field := range map[string]*string{"listen": &config.Listen, "client": &config.Client, "model": &config.Model} {
		if value, ok := a.opts[key]; ok {
			*field = value
		}
	}
	if config.Listen == "" {
		config.Listen = defaultListen
	}
	if config.Client == "" {
		config.Client = "app"
	}
	if err := config.save(); err != nil {
		return nil, err
	}
	if _, err := privateDir(config.mediaDir()); err != nil {
		return nil, err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, err
	}
	if resolved, err := filepath.EvalSymlinks(executable); err == nil {
		executable = resolved
	}
	// Claude Code gets the hooks; an agent the service drives needs none (and leaves none behind)
	if err := editSettings(config, executable, !config.driven()); err != nil {
		return nil, err
	}
	service := "not installed (--no-service): run agents-api-bridge serve"
	if a.opts["no-service"] == "" {
		if service, err = installService(executable, dir); err != nil {
			return nil, err
		}
	}
	return struct {
		Config
		Hooks   string `json:"hooks"`
		Service string `json:"service"`
	}{config, settingsPath(config.Cwd), service}, nil
}

// hookCommand runs a Claude Code hook. It never fails the session: errors go to <dir>/hooks.log.
func hookCommand(dir string, words []string, stdin io.Reader, stderr io.Writer) int {
	if len(words) != 1 {
		return 0
	}
	config, err := loadConfig(dir)
	if err != nil {
		return 0
	}
	data := readHookInput(stdin)
	switch words[0] {
	case "wait":
		return hookWait(config, data, stderr)
	case "reply":
		if err := hookReply(config, data); err != nil {
			hookLog(dir, "reply: "+fmt.Sprintf("%T", err))
		}
	}
	return 0
}

// hookLog records an error type only, never message text.
func hookLog(dir, line string) {
	file, err := os.OpenFile(filepath.Join(dir, "hooks.log"), os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	defer file.Close()
	file.WriteString(time.Now().Format("2006-01-02 15:04:05") + " " + line + "\n")
}

// viaService: with an agent the service drives (codex), only the service knows its state: ask it.
func viaService(config Config, name string, a args) (any, error) {
	method, path, body := "GET", "/status", ""
	switch name {
	case "wake", "clear":
		method, path = "POST", "/"+name
	case "model":
		model := ""
		if len(a.words) > 0 {
			model = a.words[0]
		}
		data, _ := json.Marshal(map[string]string{"model": model, "effort": a.opts["effort"]})
		method, path, body = "POST", "/model", string(data)
	}
	var result map[string]any
	code, err := apiCall(config, method, path, strings.NewReader(body), &result)
	if err != nil {
		return nil, errorf("the service does not answer on %s: %v", config.Listen, err)
	}
	if code >= 300 {
		return nil, errorf("HTTP %d: %v", code, result)
	}
	return result, nil
}
