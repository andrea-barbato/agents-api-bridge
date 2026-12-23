package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testSession = "11111111-2222-4333-8444-555555555555"

var jpeg = []byte{0xff, 0xd8, 0xff, 0xe0, 0, 0x10, 'J', 'F', 'I', 'F'}

// fixture: a configured state folder, no Claude process unless the test says so.
func fixture(t *testing.T) (Config, *store) {
	t.Helper()
	dir := t.TempDir()
	config := Config{Listen: "127.0.0.1:0", Token: "secret", Session: testSession, Cwd: filepath.Join(dir, "agent"),
		Client: "test", dir: filepath.Join(dir, "state")}
	if err := os.MkdirAll(config.Cwd, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := config.save(); err != nil {
		t.Fatal(err)
	}
	db, err := openStore(config.dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	live, alive, sleep := liveSessionFn, aliveFn, sleepFn
	liveSessionFn = func(string, string) *process { return nil }
	sleepFn = func(time.Duration) {}
	t.Cleanup(func() { liveSessionFn, aliveFn, sleepFn = live, alive, sleep })
	return config, db
}

func call(t *testing.T, h http.Handler, method, url, token string, body any) (int, map[string]any) {
	t.Helper()
	var payload bytes.Buffer
	if body != nil {
		json.NewEncoder(&payload).Encode(body)
	}
	request := httptest.NewRequest(method, url, &payload)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	recorder := httptest.NewRecorder()
	h.ServeHTTP(recorder, request)
	var out map[string]any
	json.Unmarshal(recorder.Body.Bytes(), &out)
	return recorder.Code, out
}

// transcript writes a turn the way Claude Code records it: the woken prompt carries the hook text.
func transcript(t *testing.T, dir, promptID, prompt string) string {
	t.Helper()
	path := filepath.Join(dir, "t.jsonl")
	lines := []map[string]any{
		{"type": "user", "promptId": "older", "message": map[string]any{"content": "earlier turn"}},
		{"type": "user", "promptId": promptID, "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": prompt}}}},
		{"type": "assistant", "promptId": promptID, "message": map[string]any{"content": "…"}},
	}
	var b bytes.Buffer
	for _, line := range lines {
		data, _ := json.Marshal(line)
		b.Write(append(data, '\n'))
	}
	if err := os.WriteFile(path, b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestParseArgs(t *testing.T) {
	a, err := parseArgs([]string{"hello there", "--image", "a.jpg", "--rotate-token", "--timeout=5"})
	if err != nil || len(a.words) != 1 || a.words[0] != "hello there" || a.opts["image"] != "a.jpg" ||
		a.opts["rotate-token"] != "1" || a.opts["timeout"] != "5" {
		t.Fatalf("parseArgs: %+v %v", a, err)
	}
	if _, err := parseArgs([]string{"--cwd"}); err == nil {
		t.Fatal("a missing value must be an error")
	}
}

func TestAuth(t *testing.T) {
	config, db := fixture(t)
	h := (&server{config: config, db: db}).handler()
	if code, _ := call(t, h, "GET", "/status", "", nil); code != http.StatusUnauthorized {
		t.Fatalf("no token: %d", code)
	}
	if code, _ := call(t, h, "GET", "/status", "wrong", nil); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}
	if code, out := call(t, h, "GET", "/status", "secret", nil); code != http.StatusOK || out["session"] != testSession {
		t.Fatalf("status: %d %v", code, out)
	}
}

func TestMessageRoundTrip(t *testing.T) {
	config, db := fixture(t)
	h := (&server{config: config, db: db}).handler()
	code, out := call(t, h, "POST", "/messages", "secret",
		map[string]any{"text": "what is this?", "image": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpeg)})
	if code != http.StatusCreated || out["status"] != "ready" || out["listening"] != false {
		t.Fatalf("create: %d %v", code, out)
	}
	id := int64(out["id"].(float64))
	m, _ := db.message(id)
	if !strings.Contains(m.Text, "[Image from the app saved at "+config.mediaDir()) || !strings.HasSuffix(m.Text, "what is this?") {
		t.Fatalf("model text: %q", m.Text)
	}
	if data, err := os.ReadFile(m.MediaPath); err != nil || !bytes.Equal(data, jpeg) {
		t.Fatalf("image not saved: %v", err)
	}

	// The wait hook delivers it: the woken turn's prompt is hookText; the reply hook keeps the answer.
	claimed, err := db.claim(testSession)
	if err != nil || len(claimed) != 1 || len(claimed[0].Token) != 32 {
		t.Fatalf("claim: %v %+v", err, claimed)
	}
	if code, out = call(t, h, "GET", "/messages/"+itoa(id), "secret", nil); out["status"] != "delivered" {
		t.Fatalf("after claim: %v", out)
	}
	path := transcript(t, t.TempDir(), "p1", hookText(claimed))
	err = hookReply(config, map[string]any{"session_id": testSession, "transcript_path": path, "prompt_id": "p1",
		"last_assistant_message": "  A cinnamon jar.  "})
	if err != nil {
		t.Fatal(err)
	}
	if code, out = call(t, h, "GET", "/messages/"+itoa(id)+"?wait=1", "secret", nil); out["status"] != "answered" ||
		out["reply"] != "A cinnamon jar." {
		t.Fatalf("answered: %d %v", code, out)
	}
}

func TestForgedMarkerAndNoReply(t *testing.T) {
	config, db := fixture(t)
	s := &server{config: config, db: db}
	id, _ := s.insert(&incoming{text: "hi", client: "test"})
	claimed, _ := db.claim(testSession)
	// A marker pasted into a message, with a guessed token, proves nothing.
	forged := "[app-bridge id=" + itoa(id) + " token=" + strings.Repeat("0", 32) + "] From the app «x»:\nhi"
	path := transcript(t, t.TempDir(), "p1", forged)
	hookReply(config, map[string]any{"session_id": testSession, "transcript_path": path, "prompt_id": "p1",
		"last_assistant_message": "leak"})
	if m, _ := db.message(id); m.RepliedAt.Valid {
		t.Fatal("a forged marker must not close the message")
	}
	// The real marker in another turn (prompt id) is not this turn's either.
	path = transcript(t, t.TempDir(), "p2", hookText(claimed))
	hookReply(config, map[string]any{"session_id": testSession, "transcript_path": path, "prompt_id": "p1",
		"last_assistant_message": "other turn"})
	if m, _ := db.message(id); m.RepliedAt.Valid {
		t.Fatal("another turn's reply must not close the message")
	}
	hookReply(config, map[string]any{"session_id": testSession, "transcript_path": path, "prompt_id": "p2",
		"last_assistant_message": "NO_REPLY"})
	m, _ := db.message(id)
	if v := viewOf(m); v.Status != "no_reply" || v.Reply != "" {
		t.Fatalf("NO_REPLY: %+v", v)
	}
}

func TestTurnEntriesGrowsTheWindow(t *testing.T) {
	old := transcriptTail
	transcriptTail = 64
	t.Cleanup(func() { transcriptTail = old })
	path := transcript(t, t.TempDir(), "p9", strings.Repeat("long prompt ", 50))
	entries, err := turnEntries(path, "p9")
	if err != nil || len(entries) != 2 {
		t.Fatalf("entries: %d %v", len(entries), err)
	}
	if entries, _ := turnEntries(path, ""); entries != nil {
		t.Fatal("no prompt id: no entries")
	}
}

func TestWaitDelivers(t *testing.T) {
	config, db := fixture(t)
	liveSessionFn = func(session, _ string) *process {
		if session == testSession {
			return &process{PID: int64(os.Getpid()), SessionID: session, Status: "idle"}
		}
		return nil
	}
	aliveFn = func(*process) bool { return true }
	keep := waitKeep
	waitKeep = 50 * time.Millisecond
	t.Cleanup(func() { waitKeep = keep })
	sleepFn = func(time.Duration) { time.Sleep(time.Millisecond) }

	var stderr bytes.Buffer
	data := map[string]any{"session_id": testSession, "hook_event_name": "Stop"}
	if code := hookWait(config, data, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("nothing waiting: %d %q", code, stderr.String())
	}
	s := &server{config: config, db: db}
	s.insert(&incoming{text: "hello", client: "test"})
	// While the app's /clear is being typed, nothing is delivered.
	putMeta(db, "clear_pending", testSession+"|"+itoa(time.Now().Unix()))
	if code := hookWait(config, data, &stderr); code != 0 {
		t.Fatal("delivered during a /clear")
	}
	db.Exec("DELETE FROM meta WHERE key='clear_pending'")
	if code := hookWait(config, data, &stderr); code != 2 || !markPattern.MatchString(stderr.String()) ||
		!strings.Contains(stderr.String(), "From the app «test»:\nhello") {
		t.Fatalf("deliver: %d %q", code, stderr.String())
	}
	// Another session in the same folder is not served.
	stderr.Reset()
	other := map[string]any{"session_id": "99999999-2222-4333-8444-555555555555", "hook_event_name": "Stop"}
	s.insert(&incoming{text: "again", client: "test"})
	if code := hookWait(config, other, &stderr); code != 0 {
		t.Fatal("another session got the API's message")
	}
}

func TestRebindAfterClear(t *testing.T) {
	config, db := fixture(t)
	s := &server{config: config, db: db}
	id, _ := s.insert(&incoming{text: "queued", client: "test"})
	fresh := "aaaaaaaa-2222-4333-8444-555555555555"
	liveSessionFn = func(session, _ string) *process {
		if session == testSession {
			return &process{SessionID: session} // the old session still looks live: only POST /clear proves it
		}
		return nil
	}
	rebind(config, fresh, config.Cwd)
	if apiSession(config, db) != testSession {
		t.Fatal("a session started next to the live API session must not take it over")
	}
	rebind(config, fresh, "/elsewhere")
	putMeta(db, "clear_pending", testSession+"|"+itoa(time.Now().Unix()))
	rebind(config, fresh, "/elsewhere")
	if apiSession(config, db) != testSession {
		t.Fatal("another folder must not rebind")
	}
	rebind(config, fresh, config.Cwd)
	if apiSession(config, db) != fresh || getMeta(db, "clear_pending") != "" {
		t.Fatal("POST /clear then SessionStart clear: rebind")
	}
	if m, _ := db.message(id); m.Session != fresh {
		t.Fatal("the ready message must follow the new session")
	}
	// A /clear typed in the terminal: the old session is gone from its process.
	newer := "bbbbbbbb-2222-4333-8444-555555555555"
	liveSessionFn = func(string, string) *process { return nil }
	rebind(config, newer, config.Cwd)
	if apiSession(config, db) != newer {
		t.Fatal("terminal /clear: rebind")
	}
}

func TestClearWhenClosedStartsFresh(t *testing.T) {
	config, db := fixture(t)
	s := &server{config: config, db: db}
	id, _ := s.insert(&incoming{text: "queued", client: "test"})
	result, code := clearSession(config, db)
	session := apiSession(config, db)
	if code != http.StatusOK || session == testSession || !strings.Contains(result, "starts empty") {
		t.Fatalf("clear: %d %q %s", code, result, session)
	}
	if m, _ := db.message(id); m.Session != session {
		t.Fatal("ready messages follow the fresh session")
	}
}

func TestEditSettingsKeepsTheRest(t *testing.T) {
	config, _ := fixture(t)
	path := settingsPath(config.Cwd)
	os.MkdirAll(filepath.Dir(path), 0o755)
	original := `{"model": "haiku", "hooks": {"Stop": [{"hooks": [{"type": "command", "command": "notify-send done"}]}]},
"permissions": {"allow": ["Bash(ls:*)"], "additionalDirectories": ["/data"]}}`
	os.WriteFile(path, []byte(original), 0o644)
	exe := "/opt/claude-app-bridge/claude-app-bridge"
	for range 2 { // idempotent
		if err := editSettings(config, exe, true); err != nil {
			t.Fatal(err)
		}
	}
	var settings struct {
		Model       string
		Hooks       map[string][]struct{ Hooks []map[string]any }
		Permissions struct {
			Allow                 []string
			AdditionalDirectories []string
		}
	}
	data, _ := os.ReadFile(path)
	json.Unmarshal(data, &settings)
	ours := 0
	for _, groups := range settings.Hooks {
		for _, g := range groups {
			for _, h := range g.Hooks {
				if ourCommand(h["command"].(string), config.dir) {
					ours++
				}
			}
		}
	}
	if settings.Model != "haiku" || ours != 3 || len(settings.Hooks["Stop"]) != 2 ||
		len(settings.Permissions.AdditionalDirectories) != 2 || settings.Permissions.Allow[0] != "Bash(ls:*)" {
		t.Fatalf("install: ours=%d %s", ours, data)
	}
	if err := editSettings(config, "", false); err != nil {
		t.Fatal(err)
	}
	data, _ = os.ReadFile(path)
	if strings.Contains(string(data), "claude-app-bridge hook") || !strings.Contains(string(data), "notify-send done") ||
		!strings.Contains(string(data), `"/data"`) || strings.Contains(string(data), "SessionStart") {
		t.Fatalf("remove: %s", data)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestTurnUsageCountsEachMessageOnce(t *testing.T) {
	usage := map[string]any{"input_tokens": 3.0, "output_tokens": 10.0, "cache_read_input_tokens": 1000.0, "cache_creation_input_tokens": 50.0}
	entries := []map[string]any{
		{"type": "user", "message": map[string]any{"content": "hi"}},
		{"type": "assistant", "message": map[string]any{"id": "m1", "model": "claude-haiku-5-5", "usage": usage}},
		{"type": "assistant", "message": map[string]any{"id": "m1", "model": "claude-haiku-5-5", "usage": usage}},
		{"type": "assistant", "message": map[string]any{"id": "m2", "model": "claude-haiku-5-5", "usage": usage}},
	}
	model, total := turnUsage(entries)
	if model != "claude-haiku-5-5" || total != `{"input":6,"output":20,"cache_read":2000,"cache_write":100,"calls":2}` {
		t.Fatalf("usage: %s %s", model, total)
	}
}

func TestSwitchModelTypesAndConfirms(t *testing.T) {
	config, db := fixture(t)
	liveSessionFn = func(string, string) *process {
		return &process{SessionID: testSession, Status: "idle", Tmux: "s:@1.%3"}
	}
	tmux, typed, keys, screen := findTmux, typeIntoPane, paneKeys, paneScreen
	t.Cleanup(func() { findTmux, typeIntoPane, paneKeys, paneScreen = tmux, typed, keys, screen })
	findTmux = func() string { return "/usr/bin/tmux" }
	var sent []string
	shown := "❯ "
	typeIntoPane = func(pane, text string) bool {
		sent = append(sent, pane+" "+text)
		if strings.HasPrefix(text, "/model") {
			shown = "❯ /model haiku\n Switch model?\n ❯ 1. Yes, switch\n"
		} else {
			shown = "❯ /effort low\n  ⎿  Set effort level to low\n"
		}
		return true
	}
	paneScreen = func(string) string { return shown }
	paneKeys = func(pane string, k ...string) bool {
		sent = append(sent, pane+" key "+strings.Join(k, " "))
		shown = "❯ /model haiku\n  ⎿  Set model to Haiku\n"
		return true
	}
	result, code := switchModel(config, db, "haiku", "low")
	if code != http.StatusOK || result["model"] != "Set model to Haiku" || result["effort"] != "Set effort level to low" ||
		strings.Join(sent, "|") != "%3 /model haiku|%3 key 1|%3 /effort low" || getMeta(db, "model") != "haiku" {
		t.Fatalf("switch: %d %v %v", code, result, sent)
	}
	if _, code := switchModel(config, db, "haiku; rm -rf", ""); code != http.StatusBadRequest {
		t.Fatal("a model name with spaces or symbols must be refused")
	}
	liveSessionFn = func(string, string) *process {
		return &process{SessionID: testSession, Status: "busy", Tmux: "s:@1.%3"}
	}
	if _, code := switchModel(config, db, "sonnet", ""); code != http.StatusConflict {
		t.Fatal("busy: 409")
	}
}

func TestSeveralImages(t *testing.T) {
	config, db := fixture(t)
	h := (&server{config: config, db: db}).handler()
	b64 := base64.StdEncoding.EncodeToString(jpeg)
	code, out := call(t, h, "POST", "/messages", "secret", map[string]any{"text": "same work", "images": []any{b64, map[string]any{"base64": b64}, b64}})
	if code != http.StatusCreated {
		t.Fatalf("create: %d %v", code, out)
	}
	m, _ := db.message(int64(out["id"].(float64)))
	paths := strings.Split(m.MediaPath, "\n")
	if len(paths) != 3 || !strings.HasPrefix(m.Text, "[3 images from the app, saved at ") || !strings.HasSuffix(paths[2], "-3.jpg") {
		t.Fatalf("three images: %q %v", m.Text, paths)
	}
	many := make([]any, imagesMax+1)
	for i := range many {
		many[i] = b64
	}
	if code, _ := call(t, h, "POST", "/messages", "secret", map[string]any{"images": many}); code != http.StatusBadRequest {
		t.Fatal("too many images must be refused")
	}
	if code, _ := call(t, h, "POST", "/messages", "secret", map[string]any{"images": []any{base64.StdEncoding.EncodeToString([]byte("not an image"))}}); code != http.StatusBadRequest {
		t.Fatal("a non-image must be refused")
	}
}

// TestFakeCodex is not a test: with FAKE_CODEX=1 the test binary plays `codex app-server` for TestCodexDriver.
func TestFakeCodex(t *testing.T) {
	if os.Getenv("FAKE_CODEX") != "1" {
		t.Skip("helper process")
	}
	out := json.NewEncoder(os.Stdout)
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<24)
	threads := 0
	for in.Scan() {
		var m struct {
			ID     any            `json:"id"`
			Method string         `json:"method"`
			Params map[string]any `json:"params"`
		}
		json.Unmarshal(in.Bytes(), &m)
		switch m.Method {
		case "initialize":
			out.Encode(map[string]any{"id": m.ID, "result": map[string]any{}})
		case "thread/resume":
			out.Encode(map[string]any{"id": m.ID, "error": map[string]any{"code": 1, "message": "no such thread"}})
		case "thread/start":
			threads++
			out.Encode(map[string]any{"id": m.ID, "result": map[string]any{"thread": map[string]any{"id": sprintf("thread-%d-%v", threads, m.Params["model"])}}})
		case "turn/start":
			input := m.Params["input"].([]any)
			text := input[0].(map[string]any)["text"].(string)
			thread := m.Params["threadId"].(string)
			out.Encode(map[string]any{"id": m.ID, "result": map[string]any{"turn": map[string]any{"id": "turn-1"}}})
			out.Encode(map[string]any{"method": "item/completed", "params": map[string]any{"turnId": "turn-1", "threadId": thread,
				"item": map[string]any{"type": "agentMessage", "text": sprintf("%s | %s | %d images | %v", thread, strings.Split(text, "\n")[len(strings.Split(text, "\n"))-1], len(input)-1, m.Params["effort"])}}})
			out.Encode(map[string]any{"method": "thread/tokenUsage/updated", "params": map[string]any{"turnId": "turn-1",
				"tokenUsage": map[string]any{"last": map[string]any{"inputTokens": 1200, "cachedInputTokens": 1000, "outputTokens": 7}}}})
			out.Encode(map[string]any{"method": "turn/completed", "params": map[string]any{"turn": map[string]any{"id": "turn-1", "status": "completed"}}})
		}
	}
	os.Exit(0)
}

func TestCodexDriver(t *testing.T) {
	config, db := fixture(t)
	config.Agent, config.Model = "codex", "gpt-test"
	command := codexCommand
	t.Cleanup(func() { codexCommand = command })
	codexCommand = func(string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], "-test.run=^TestFakeCodex$")
		cmd.Env = append(os.Environ(), "FAKE_CODEX=1")
		return cmd
	}
	sleepFn = time.Sleep
	s := &server{config: config, db: db, drive: newCodexDriver(config, db)}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go s.drive.run(stop)
	h := s.handler()
	wait := func(id int64) map[string]any {
		t.Helper()
		_, out := call(t, h, "GET", "/messages/"+itoa(id)+"?wait=10", "secret", nil)
		return out
	}
	b64 := base64.StdEncoding.EncodeToString(jpeg)
	_, out := call(t, h, "POST", "/messages", "secret", map[string]any{"text": "first", "images": []any{b64, b64}})
	first := wait(int64(out["id"].(float64)))
	if first["status"] != "answered" || first["reply"] != "thread-1-gpt-test | first | 2 images | <nil>" || first["model"] != "gpt-test" {
		t.Fatalf("first turn: %v", first)
	}
	if usage, _ := json.Marshal(first["usage"]); string(usage) != `{"cache_read":1000,"cache_write":0,"input":200,"output":7,"reasoning":0}` {
		t.Fatalf("usage: %s", usage)
	}
	m, _ := db.message(int64(out["id"].(float64)))
	if !strings.HasPrefix(m.Text, "[2 images from the app attached to this message.]") {
		t.Fatalf("model text for codex: %q", m.Text)
	}
	// /model then /clear: a new thread with the new model, the effort from the next turn
	if code, _ := call(t, h, "POST", "/model", "secret", map[string]any{"model": "gpt-other", "effort": "low"}); code != http.StatusOK {
		t.Fatal("model")
	}
	if code, out := call(t, h, "POST", "/clear", "secret", nil); code != http.StatusOK || out["session"] != "thread-2-gpt-other" {
		t.Fatalf("clear: %d %v", code, out)
	}
	_, out = call(t, h, "POST", "/messages", "secret", map[string]any{"text": "second"})
	if second := wait(int64(out["id"].(float64))); second["reply"] != "thread-2-gpt-other | second | 0 images | low" {
		t.Fatalf("second turn: %v", second)
	}
	if code, out := call(t, h, "GET", "/status", "secret", nil); code != http.StatusOK || out["open"] != true || out["session"] != "thread-2-gpt-other" {
		t.Fatalf("status: %v", out)
	}
}

func TestTurnEntriesWithABigImageInTheTurn(t *testing.T) {
	old := transcriptTail
	transcriptTail = 2000
	t.Cleanup(func() { transcriptTail = old })
	path := filepath.Join(t.TempDir(), "t.jsonl")
	lines := []map[string]any{
		{"type": "user", "promptId": "older", "message": map[string]any{"content": "earlier turn"}},
		{"type": "user", "promptId": "p1", "message": map[string]any{"content": "[app-bridge id=1 token=" + strings.Repeat("a", 32) + "] From the app «x»:\nhi"}},
		{"type": "api-request", "blob": strings.Repeat("x", 3000)}, // no prompt id, bigger than the first window
		{"type": "user", "promptId": "p1", "message": map[string]any{"content": []any{map[string]any{"type": "tool_result", "content": strings.Repeat("y", 1500)}}}},
		{"type": "assistant", "message": map[string]any{"content": "done"}},
	}
	var b bytes.Buffer
	for _, line := range lines {
		data, _ := json.Marshal(line)
		b.Write(append(data, '\n'))
	}
	os.WriteFile(path, b.Bytes(), 0o600)
	entries, err := turnEntries(path, "p1")
	if err != nil || len(entries) != 4 || len(markers(entries)) != 1 {
		t.Fatalf("the turn must start at its first prompt, not at the image read back: %d entries, %v", len(entries), markers(entries))
	}
}

func TestInstancesSharingAFolderKeepEachOthersHooks(t *testing.T) {
	config, _ := fixture(t)
	other := config
	other.dir = filepath.Join(t.TempDir(), "other")
	os.MkdirAll(other.dir, 0o700)
	if err := editSettings(config, "/bin/claude-app-bridge", true); err != nil {
		t.Fatal(err)
	}
	if err := editSettings(other, "/bin/claude-app-bridge", false); err != nil { // e.g. an agy instance: no hooks of its own
		t.Fatal(err)
	}
	data, _ := os.ReadFile(settingsPath(config.Cwd))
	if strings.Count(string(data), "--dir "+shellQuote(config.dir)) != 3 {
		t.Fatalf("the other instance's setup removed these hooks: %s", data)
	}
}
