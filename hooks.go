package main

// Claude Code hooks, installed in the agent folder's .claude/settings.local.json (only sessions started
// there run them):
//
// wait   SessionStart + Stop, asyncRewake: waits in code for the API session's messages and wakes the
//        model with them (exit 2: Claude Code shows the hook's stderr to the model as a new turn).
//        Claude Code starts it again after every turn, so the model never calls a tool to listen.
// reply  Stop (async): when the turn was started by app messages, keeps the final message as their reply.
//        NO_REPLY closes them without one.

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	hookTimeout   = 7 * 86400 // seconds (JavaScript timers top out at ~24.8 days)
	hookKeep      = (hookTimeout - 3600) * time.Second
	rewakeMessage = "Message from your app for this session:"
	noReply       = "NO_REPLY"
	clearWindow   = 2 * time.Minute // a SessionStart "clear" this soon after POST /clear is the API session's
)

// Test seams: how often the waiter looks for messages, how long it keeps waiting, how many 250 ms steps it
// waits for the session's process file at startup.
var (
	hookPoll    = 250 * time.Millisecond
	waitKeep    = hookKeep
	startupWait = 40
)

var markPattern = regexp.MustCompile(`(?m)^\[app-bridge id=([0-9]+) token=([0-9a-f]{32})\]`)

// apiSession is the session the API talks to: the configured one, or the one that replaced it after a
// /clear (Claude Code gives the cleared session a new id; rebind follows it).
func apiSession(config Config, q Q) string {
	if q != nil {
		if live := getMeta(q, "session_live"); live != "" {
			return live
		}
	} else if live := readOnlyMeta(config.dir, "session_live"); live != "" {
		return live
	}
	return config.Session
}

func hookSession(data map[string]any) string {
	id, _ := data["session_id"].(string)
	session, ok := normalUUID(id)
	if !ok {
		return ""
	}
	return session
}

func str(data map[string]any, key string) string {
	value, _ := data[key].(string)
	return value
}

// hookText: the rules once per wake, then each message under its marker.
func hookText(messages []message) string {
	parts := []string{"Messages from the owner of this session (the user), sent by their own app through " +
		"claude-app-bridge. Your final message goes back to the app as the reply (only NO_REPLY sends nothing)."}
	for _, m := range messages {
		parts = append(parts, "[app-bridge id="+strconv.FormatInt(m.ID, 10)+" token="+m.Token+"] From the app «"+
			m.Client+"»:\n"+m.Text)
	}
	return strings.Join(parts, "\n\n")
}

// hookWait returns 2 with the messages written to stderr when some arrive, 0 otherwise.
func hookWait(config Config, data map[string]any, stderr io.Writer) int {
	session := hookSession(data)
	if session == "" {
		return 0
	}
	if str(data, "hook_event_name") == "SessionStart" && str(data, "source") == "clear" {
		rebind(config, session, str(data, "cwd"))
	}
	if apiSession(config, nil) != session { // cheap: a read-only look, no write transaction
		return 0
	}
	// At SessionStart Claude Code can run the hook before it writes sessions/<pid>.json: look for a few seconds.
	p := liveSessionFn(session, config.ClaudeHome)
	for i := 0; p == nil && i < startupWait; i++ {
		sleepFn(250 * time.Millisecond)
		p = liveSessionFn(session, config.ClaudeHome)
	}
	if p == nil { // not an interactive session we can watch (e.g. claude -p)
		return 0
	}
	// One waiter per Claude Code process: a resumed session gets its own, a dead one's lock is free.
	release, err := lockFile(filepath.Join(config.dir, "wait-"+session+"-"+strconv.FormatInt(p.PID, 10)+".lock"))
	if err != nil {
		return 0
	}
	defer release() // the lock file is kept: unlinking it while held lets another waiter create a new one
	db, err := openStore(config.dir)
	if err != nil {
		return 0
	}
	defer db.Close()
	deadline := time.Now().Add(waitKeep)
	for n := 0; time.Now().Before(deadline) && aliveFn(p); n++ {
		// After a /clear the same process runs a new session: this waiter's session is gone.
		if n%40 == 39 && liveSessionFn(session, config.ClaudeHome) == nil {
			return 0
		}
		// Not while the app's /clear is being typed: the message would land in the session being cleared.
		if db.hasReady(session) && !clearPending(db, session) {
			if current := liveSessionFn(session, config.ClaudeHome); current == nil || !current.busy() {
				messages, err := db.claim(session)
				if err != nil {
					return 0
				}
				if len(messages) > 0 {
					putMeta(db, "waiter_seen", strconv.FormatFloat(now(), 'f', 3, 64))
					io.WriteString(stderr, hookText(messages)+"\n")
					return 2
				}
			}
		}
		sleepFn(hookPoll)
	}
	return 0
}

// clearPending: POST /clear typed /clear into this session less than clearWindow ago.
func clearPending(q Q, session string) bool {
	parts := strings.SplitN(getMeta(q, "clear_pending"), "|", 2)
	if len(parts) != 2 || parts[0] != session {
		return false
	}
	at, _ := strconv.ParseFloat(parts[1], 64)
	return now()-at < clearWindow.Seconds()
}

// rebind: the API session restarting in the agent's folder with a new id after a /clear becomes the API
// session, and its messages not yet delivered follow it. A /clear from the app (POST /clear, within
// clearWindow) or one typed in the terminal (the old session's process now runs the new one) both count.
func rebind(config Config, session, cwd string) {
	if session == "" || cwd == "" || config.Cwd == "" || filepath.Clean(cwd) != filepath.Clean(config.Cwd) {
		return
	}
	db, err := openStore(config.dir)
	if err != nil {
		return
	}
	defer db.Close()
	db.tx(func(q Q) error {
		old := apiSession(config, q)
		if old == "" || old == session {
			return nil
		}
		if !clearPending(q, old) && liveSessionFn(old, config.ClaudeHome) != nil {
			return nil // another session started in the same folder: the API session is still running
		}
		if err := putMeta(q, "session_live", session); err != nil {
			return err
		}
		if _, err := q.Exec("UPDATE messages SET session=? WHERE session=? AND status='ready'", session, old); err != nil {
			return err
		}
		_, err := q.Exec("DELETE FROM meta WHERE key='clear_pending'")
		return err
	})
}

// --- reply ---

// entryTexts: text that reached the model as input (prompts, absorbed queued messages); not tool
// output, not the assistant's own words.
func entryTexts(entry map[string]any) []string {
	var texts []string
	switch str(entry, "type") {
	case "user":
		message, _ := entry["message"].(map[string]any)
		switch content := message["content"].(type) {
		case string:
			texts = append(texts, content)
		case []any:
			for _, item := range content {
				if part, ok := item.(map[string]any); ok && str(part, "type") == "text" {
					texts = append(texts, str(part, "text"))
				}
			}
		}
	case "attachment":
		// File contents and other attachments are data; a queued prompt is input.
		if attachment, ok := entry["attachment"].(map[string]any); ok && str(attachment, "type") == "queued_command" {
			texts = append(texts, str(attachment, "prompt"))
		}
	}
	return texts
}

// transcriptTail is the first window read from the end of a transcript (tests shrink it).
var transcriptTail int64 = 1 << 20

// turnEntries: the transcript entries of the turn that just ended, identified by its prompt id.
func turnEntries(transcript, promptID string) ([]map[string]any, error) {
	if promptID == "" {
		return nil, nil // without a turn identity, never guess from the latest prompt
	}
	file, err := os.Open(transcript)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	size := info.Size()
	var entries []map[string]any
	first := -1
	for window := transcriptTail; ; window *= 4 {
		start := max(0, size-window)
		if _, err := file.Seek(start, io.SeekStart); err != nil {
			return nil, err
		}
		data, err := io.ReadAll(file)
		if err != nil {
			return nil, err
		}
		lines := bytes.Split(data, []byte("\n"))
		if start > 0 && len(lines) > 0 {
			lines = lines[1:] // the first line of a window is cut
		}
		entries = entries[:0]
		for _, line := range lines {
			var entry map[string]any
			if json.Unmarshal(line, &entry) == nil && entry != nil {
				entries = append(entries, entry)
			}
		}
		first = -1
		before := false
		for i, entry := range entries {
			id := str(entry, "promptId")
			if id == promptID {
				first = i
				break
			}
			before = before || id != "" // an older turn's entry: the window reaches back past this turn's start
		}
		// The turn starts at the first entry with its prompt id. Seen whole only if an entry of an older turn precedes
		// it in the window: entries without a prompt id (API requests, attachments, a big image read back) can be part
		// of this turn too, and the turn's first prompt can lie before the window.
		if (first >= 0 && before) || start == 0 {
			break
		}
	}
	if first < 0 {
		return nil, nil
	}
	var found []map[string]any
	for _, entry := range entries[first:] {
		if id, present := entry["promptId"]; present && id != nil && id != promptID {
			break // another turn can already have started while this async Stop was running
		}
		found = append(found, entry)
	}
	return found, nil
}

type marker struct {
	id    int64
	token string
}

func markers(entries []map[string]any) []marker {
	var found []marker
	for _, entry := range entries {
		for _, text := range entryTexts(entry) {
			for _, m := range markPattern.FindAllStringSubmatch(text, -1) {
				if id, err := strconv.ParseInt(m[1], 10, 64); err == nil {
					found = append(found, marker{id, m[2]})
				}
			}
		}
	}
	return found
}

// hookReply keeps the final message of a turn started by app messages as their reply.
func hookReply(config Config, data map[string]any) error {
	session, transcript := hookSession(data), str(data, "transcript_path")
	if session == "" || transcript == "" {
		return nil
	}
	db, err := openStore(config.dir)
	if err != nil {
		return err
	}
	defer db.Close()
	// Any session: after a /clear the turn runs under the new id; the random token proves the delivery.
	pending, err := queryMessages(db, "status='delivered' AND replied_at IS NULL")
	if err != nil || len(pending) == 0 {
		return err
	}
	entries, err := turnEntries(transcript, str(data, "prompt_id"))
	if err != nil {
		return err
	}
	tokens := map[int64]string{}
	for _, m := range pending {
		tokens[m.ID] = m.Token
	}
	var answered []int64
	for _, m := range markers(entries) {
		if token, ok := tokens[m.id]; ok && token == m.token {
			answered = append(answered, m.id)
			delete(tokens, m.id)
		}
	}
	if len(answered) == 0 {
		return nil
	}
	text := strings.TrimSpace(str(data, "last_assistant_message"))
	var reply any = text
	if text == "" || text == noReply {
		reply = nil
	}
	model, usage := turnUsage(entries)
	err = db.tx(func(q Q) error {
		at := now()
		for _, id := range answered {
			if _, err := q.Exec("UPDATE messages SET reply=?, replied_at=?, model=NULLIF(?, ''), usage=NULLIF(?, '') WHERE id=?",
				reply, at, model, usage, id); err != nil {
				return err
			}
		}
		return nil
	})
	// Claude Code can write the turn's assistant entries after the Stop hooks start: the reply is already
	// stored for the app, the tokens follow when they appear (this hook is async).
	for i := 0; err == nil && usage == "" && i < usageRetries; i++ {
		sleepFn(250 * time.Millisecond)
		if entries, err = turnEntries(transcript, str(data, "prompt_id")); err != nil {
			break
		}
		if model, usage = turnUsage(entries); usage != "" {
			for _, id := range answered {
				db.Exec("UPDATE messages SET model=NULLIF(?, ''), usage=? WHERE id=?", model, usage, id)
			}
		}
	}
	return err
}

// usageRetries × 250 ms: how long the reply hook waits for the turn's tokens in the transcript.
var usageRetries = 40

// turnUsage: the model and the tokens of a turn, from its assistant entries. Claude Code writes one entry per
// content block, each with the message's usage: one count per message id.
func turnUsage(entries []map[string]any) (string, string) {
	type tokens struct {
		Input      int64 `json:"input"`
		Output     int64 `json:"output"`
		CacheRead  int64 `json:"cache_read"`
		CacheWrite int64 `json:"cache_write"`
		Calls      int   `json:"calls"`
	}
	model := ""
	byMessage := map[string]map[string]any{}
	var order []string
	for _, entry := range entries {
		message, _ := entry["message"].(map[string]any)
		usage, _ := message["usage"].(map[string]any)
		if str(entry, "type") != "assistant" || usage == nil {
			continue
		}
		if m := str(message, "model"); m != "" && m != "<synthetic>" {
			model = m
		}
		id := str(message, "id")
		if _, seen := byMessage[id]; !seen {
			order = append(order, id)
		}
		byMessage[id] = usage
	}
	if len(order) == 0 {
		return model, ""
	}
	var total tokens
	number := func(usage map[string]any, key string) int64 { f, _ := usage[key].(float64); return int64(f) }
	for _, id := range order {
		usage := byMessage[id]
		total.Input += number(usage, "input_tokens")
		total.Output += number(usage, "output_tokens")
		total.CacheRead += number(usage, "cache_read_input_tokens")
		total.CacheWrite += number(usage, "cache_creation_input_tokens")
		total.Calls++
	}
	data, _ := json.Marshal(total)
	return model, string(data)
}

// --- settings.local.json ---

// ourCommand recognizes this program's hook commands.
// Only this instance's (its --dir): instances sharing an agent folder must not remove each other's hooks
// (an agy instance's setup removed the Claude instance's, and /clear stopped rebinding).
func ourCommand(command, dir string) bool {
	return (strings.Contains(command, " hook wait ") || strings.Contains(command, " hook reply ")) &&
		strings.HasSuffix(command, " --dir "+shellQuote(dir))
}

func settingsPath(cwd string) string { return filepath.Join(cwd, ".claude", "settings.local.json") }

// editSettings adds (or removes) our hooks and the media folder (permissions.additionalDirectories, so
// the session reads the app's images without asking) in the agent folder's settings.local.json. Every
// other setting is kept as it is; the file is backed up into the state folder first.
func editSettings(config Config, executable string, install bool) error {
	path := settingsPath(config.Cwd)
	original, err := os.ReadFile(path)
	if os.IsNotExist(err) && !install {
		return nil
	}
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	settings := map[string]json.RawMessage{}
	if len(bytes.TrimSpace(original)) > 0 {
		if err := json.Unmarshal(original, &settings); err != nil {
			return errorf("%s is not valid JSON: fix it, then run setup again", path)
		}
	}
	hooks := map[string][]json.RawMessage{}
	if raw, ok := settings["hooks"]; ok {
		if err := json.Unmarshal(raw, &hooks); err != nil {
			return errorf("%s: \"hooks\" is not an object of lists", path)
		}
	}
	for event, groups := range hooks {
		var kept []json.RawMessage
		for _, raw := range groups {
			if group, ok := withoutOurs(raw, config.dir); ok {
				kept = append(kept, group)
			}
		}
		if len(kept) > 0 {
			hooks[event] = kept
		} else {
			delete(hooks, event)
		}
	}
	permissions := map[string]json.RawMessage{}
	if raw, ok := settings["permissions"]; ok {
		if err := json.Unmarshal(raw, &permissions); err != nil {
			return errorf("%s: \"permissions\" is not an object", path)
		}
	}
	var dirs []string
	if raw, ok := permissions["additionalDirectories"]; ok {
		json.Unmarshal(raw, &dirs)
	}
	media := config.mediaDir()
	dirs = without(dirs, media)
	if install {
		command := func(action string) string {
			return shellQuote(executable) + " hook " + action + " --dir " + shellQuote(config.dir)
		}
		wait := map[string]any{"type": "command", "command": command("wait"), "asyncRewake": true,
			"timeout": hookTimeout, "rewakeMessage": rewakeMessage, "rewakeSummary": "App"}
		reply := map[string]any{"type": "command", "command": command("reply"), "async": true, "timeout": 120}
		add := func(event string, handlers ...any) {
			group, _ := json.Marshal(map[string]any{"hooks": handlers})
			hooks[event] = append(hooks[event], group)
		}
		add("SessionStart", wait)
		add("Stop", reply, wait)
		dirs = append(dirs, media)
	}
	setRaw(settings, "hooks", hooks, len(hooks) > 0)
	setRaw(permissions, "additionalDirectories", dirs, len(dirs) > 0)
	setRaw(settings, "permissions", permissions, len(permissions) > 0)
	if len(original) > 0 {
		if err := os.WriteFile(filepath.Join(config.dir, "settings.local.json.bak"), original, 0o600); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, _ := json.MarshalIndent(settings, "", "  ")
	return writeFileAtomic(path, append(data, '\n'), 0o600)
}

// withoutOurs drops our handlers from one hook group; false when nothing of the group is left.
func withoutOurs(raw json.RawMessage, dir string) (json.RawMessage, bool) {
	var group map[string]json.RawMessage
	if json.Unmarshal(raw, &group) != nil {
		return raw, true
	}
	var handlers []json.RawMessage
	if json.Unmarshal(group["hooks"], &handlers) != nil {
		return raw, true
	}
	var kept []json.RawMessage
	for _, h := range handlers {
		var handler struct{ Command string }
		if json.Unmarshal(h, &handler) == nil && ourCommand(handler.Command, dir) {
			continue
		}
		kept = append(kept, h)
	}
	if len(kept) == len(handlers) {
		return raw, true
	}
	if len(kept) == 0 {
		return nil, false
	}
	group["hooks"], _ = json.Marshal(kept)
	out, _ := json.Marshal(group)
	return out, true
}

func setRaw[T any](object map[string]json.RawMessage, key string, value T, keep bool) {
	if !keep {
		delete(object, key)
		return
	}
	object[key], _ = json.Marshal(value)
}

func without(list []string, item string) []string {
	var kept []string
	for _, value := range list {
		if filepath.Clean(value) != filepath.Clean(item) {
			kept = append(kept, value)
		}
	}
	return kept
}

// shellQuote: Claude Code runs hook commands through a shell.
func shellQuote(s string) string {
	if s != "" && strings.Trim(s, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789/._-+=:,@") == "" {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func readHookInput(r io.Reader) map[string]any {
	var data map[string]any
	raw, _ := io.ReadAll(r)
	json.Unmarshal(raw, &data)
	return data
}
