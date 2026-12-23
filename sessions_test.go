package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Run this test binary in place of Claude. Blocking after the first delta
// makes a buffered response fail the streaming test deterministically.
func TestClaudeChild(t *testing.T) {
	if os.Getenv("FAKE_MANAGED_CLAUDE") != "1" {
		t.Skip("helper process")
	}
	out := json.NewEncoder(os.Stdout)
	in := json.NewDecoder(os.Stdin)
	var id, mode string
	for i, arg := range os.Args {
		if arg == "--session-id" || arg == "--resume" {
			mode, id = arg, os.Args[i+1]
		}
	}
	for n := 1; ; n++ {
		var msg struct {
			UUID    string
			Message struct{ Content []struct{ Type, Text string } }
		}
		if in.Decode(&msg) != nil {
			os.Exit(0)
		}
		content := msg.Message.Content
		text := content[len(content)-1].Text
		if text == "exit" {
			os.Exit(3)
		}
		out.Encode(object{"type": "user", "uuid": msg.UUID, "session_id": id})
		delta := func(kind, text, parent string) {
			out.Encode(object{"type": "stream_event", "session_id": id, "parent_tool_use_id": parent, "event": object{"type": "content_block_delta", "delta": object{"type": kind, "text": text}}})
		}
		delta("thinking_delta", "secret thinking", "")
		delta("text_delta", "secret subagent", "tool-1")
		delta("text_delta", text, "")
		out.Encode(object{"type": "stream_event", "event": object{"type": "message_stop"}})
		if text == "block" {
			for {
				if _, err := os.Stat(id + ".go"); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if text == "error" {
			out.Encode(object{"type": "result", "is_error": true, "result": "secret error"})
			continue
		}
		tail := fmt.Sprintf(" %d %s %d", n, mode, len(content))
		delta("text_delta", tail, "")
		out.Encode(object{"type": "result", "subtype": "success", "result": text + tail, "usage": object{"input_tokens": 7, "output_tokens": 4}})
	}
}

func managedFixture(t *testing.T) (*server, http.Handler) {
	t.Helper()
	c, db := fixture(t)
	home := t.TempDir()
	old, oldFind := homeDir, findClaude
	homeDir = func() string { return home }
	t.Cleanup(func() { homeDir, findClaude = old, oldFind })
	script := filepath.Join(home, "claude")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec "+shellQuote(os.Args[0])+" -test.run=^TestClaudeChild$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	findClaude = func(string) string { return script }
	t.Setenv("FAKE_MANAGED_CLAUDE", "1")
	t.Setenv("GORACE", "atexit_sleep_ms=0")
	s := &server{config: c, db: db}
	h := s.handler()
	t.Cleanup(s.pool.shutdown)
	return s, h
}

func managedChat(t *testing.T, h http.Handler) (string, string) {
	t.Helper()
	code, out := call(t, h, "POST", "/sessions", "secret", object{"model": "haiku"})
	if code != 201 {
		t.Fatalf("new: %d %v", code, out)
	}
	return out["session_id"].(string), out["session_key"].(string)
}

func askBody(id string, text any, stream bool) object {
	return object{"session_id": id, "model": "haiku", "max_tokens": 500, "stream": stream, "messages": []object{{"role": "user", "content": text}}}
}

func TestManagedCredentials(t *testing.T) {
	s, h := managedFixture(t)
	id, key := managedChat(t, h)
	other, wrong := managedChat(t, h)
	var stored []byte
	if err := s.db.QueryRow("SELECT digest FROM api_sessions WHERE id=?", id).Scan(&stored); err != nil || len(stored) != 32 || !bytes.Equal(stored, digest(key)) {
		t.Fatal("expected scoped digest", err)
	}
	for _, auth := range []string{"", "secret", wrong, "sk-session-invalid"} {
		if code, _ := call(t, h, "GET", "/sessions/"+id+"/messages", auth, nil); code != 404 {
			t.Errorf("history exposed: %d", code)
		}
		if code, _ := call(t, h, "POST", "/v1/messages", auth, askBody(id, "test", false)); code == 200 {
			t.Error("wrong credential accepted")
		}
	}
	for _, path := range []string{"/sessions", "/messages", "/subscription", "/wake", "/v1/chat/completions"} {
		if code, _ := call(t, h, "POST", path, key, askBody("", "test", false)); code < 400 {
			t.Errorf("scoped key could access %s", path)
		}
	}
	if code, _ := call(t, h, "GET", "/sessions/"+testSession, key, nil); code != 404 {
		t.Fatal("legacy session exposed")
	}
	if code, _ := call(t, h, "GET", "/sessions/"+other, key, nil); code != 404 {
		t.Fatal("cross-session access")
	}
	if code, result := call(t, h, "GET", "/sessions", "secret", nil); code != 200 || strings.Contains(fmt.Sprint(result), "sk-session-") {
		t.Fatal("session listing")
	}
	rotated, err := sessionKeyCommand(s.db, []string{"rotate", id})
	if err != nil {
		t.Fatal(err)
	}
	fresh := rotated.(object)["session_key"].(string)
	if code, _ := call(t, h, "GET", "/sessions/"+id, key, nil); code != 404 {
		t.Fatal("old key still valid")
	}
	if code, _ := call(t, h, "GET", "/sessions/"+id, fresh, nil); code != 200 {
		t.Fatal("rotation failed")
	}
	if _, err := sessionKeyCommand(s.db, []string{"revoke", id}); err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, h, "GET", "/sessions/"+id, fresh, nil); code != 404 {
		t.Fatal("revocation failed")
	}
	if _, err := sessionKeyCommand(s.db, []string{"rotate", testSession}); err == nil {
		t.Fatal("generated key for personal chat")
	}
}

func TestManagedContinuity(t *testing.T) {
	s, h := managedFixture(t)
	code, out := call(t, h, "POST", "/v1/chat/completions", "secret", askBody("", "one", false))
	if code != 200 || !strings.Contains(fmt.Sprint(out["choices"]), "one 1 --session-id 1") {
		t.Fatalf("first: %d %v", code, out)
	}
	id, key := out["session_id"].(string), out["session_key"].(string)
	req := askBody(id, "two", false)
	req["messages"] = []object{{"role": "user", "content": "one"}, {"role": "assistant", "content": "one 1 --session-id 1"}, {"role": "user", "content": "two"}}
	code, out = call(t, h, "POST", "/v1/messages", key, req)
	if code != 200 || out["session_key"] != nil || out["session_id"] != id || !strings.Contains(fmt.Sprint(out["content"]), "two 2 --session-id 1") {
		t.Fatalf("next: %d %v", code, out)
	}
	if code, _ := call(t, h, "POST", "/v1/messages", key, req); code != 409 {
		t.Fatal("history replayed")
	}
	if code, _ := call(t, h, "POST", "/sessions/"+id+"/close", key, nil); code != 200 {
		t.Fatal("close")
	}
	db, err := openStore(s.config.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	restarted := &server{config: s.config, db: db}
	h = restarted.handler()
	defer restarted.pool.shutdown()
	code, out = call(t, h, "POST", "/v1/messages", key, askBody(id, "three", false))
	if code != 200 || !strings.Contains(fmt.Sprint(out["content"]), "three 1 --resume") {
		t.Fatalf("resume: %d %v", code, out)
	}
	if rows, err := restarted.history(id); err != nil || len(rows) != 6 {
		t.Fatalf("turn count %v %v", rows, err)
	}
	code, out = call(t, h, "POST", "/sessions/"+id+"/clear", key, nil)
	if code != 201 || out["session_key"] == key || out["session_id"] == id {
		t.Fatal("clear must replace both credentials")
	}
	if code, _ := call(t, h, "GET", "/sessions/"+id, key, nil); code != 404 {
		t.Fatal("old session still accessible")
	}
}

func streamRequest(t *testing.T, url, id, key string) *http.Response {
	t.Helper()
	b, _ := json.Marshal(askBody(id, "block", true))
	req, _ := http.NewRequest("POST", url+"/v1/messages", bytes.NewReader(b))
	req.Header.Set("x-api-key", key)
	req.Header.Set("anthropic-version", "2026-10-21")
	res, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		t.Fatal(res.Status)
	}
	return res
}

func TestManagedParallelStreams(t *testing.T) {
	s, h := managedFixture(t)
	ts := httptest.NewServer(h)
	defer ts.Close()
	var streams []*http.Response
	for i := 0; i < 3; i++ {
		r := streamRequest(t, ts.URL, "", "secret")
		streams = append(streams, r)
		defer r.Body.Close()
	}
	id := streams[0].Header.Get("X-Session-Id")
	key := streams[0].Header.Get("X-Session-Key")
	done := make(chan object, 1)
	go func() { _, out := call(t, h, "POST", "/v1/messages", key, askBody(id, "after", false)); done <- out }()
	for _, r := range streams {
		sid := r.Header.Get("X-Session-Id")
		rid := r.Header.Get("X-Request-Id")
		if sid == "" || rid == "" || r.Header.Get("X-Session-Key") == "" {
			t.Fatal("missing header")
		}
		scan := bufio.NewScanner(r.Body)
		released, finished := false, false
		for scan.Scan() {
			line := scan.Text()
			if !strings.HasPrefix(line, "data: ") {
				continue
			}
			if strings.Contains(line, "secret") || strings.Contains(line, "sk-session-") || !strings.Contains(line, rid) || !strings.Contains(line, sid) {
				t.Fatalf("bad event %s", line)
			}
			if strings.Contains(line, `"text":"block"`) {
				if sid == id {
					select {
					case <-done:
						t.Fatal("second request bypassed gate")
					default:
					}
				}
				if err := os.WriteFile(filepath.Join(s.config.Cwd, sid+".go"), nil, 0600); err != nil {
					t.Fatal(err)
				}
				released = true
			}
			if strings.Contains(line, "message_stop") {
				finished = true
			}
		}
		if !released || !finished || scan.Err() != nil {
			t.Fatalf("stream: %v", scan.Err())
		}
	}
	select {
	case out := <-done:
		if !strings.Contains(fmt.Sprint(out), "after 2 --session-id") {
			t.Fatalf("queue: %v", out)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("queue blocked")
	}
}

func TestManagedStopAndErrors(t *testing.T) {
	s, h := managedFixture(t)
	ts := httptest.NewServer(h)
	defer ts.Close()
	id, key := managedChat(t, h)
	r := streamRequest(t, ts.URL, id, key)
	defer r.Body.Close()
	if code, _ := call(t, h, "POST", "/sessions/"+id+"/close", key, nil); code != 409 {
		t.Fatal("busy close should conflict")
	}
	if code, _ := call(t, h, "POST", "/sessions/"+id+"/stop", key, nil); code != 200 {
		t.Fatal("stop")
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil || !bytes.Contains(raw, []byte("event: error")) {
		t.Fatalf("stop %s %v", raw, err)
	}
	for _, prompt := range []string{"error", "exit"} {
		if code, out := call(t, h, "POST", "/v1/messages", key, askBody(id, prompt, false)); code != 502 || strings.Contains(fmt.Sprint(out), "secret error") {
			t.Fatalf("failed turn %d %v", code, out)
		}
	}
	if items, err := s.history(id); err != nil || len(items) != 0 {
		t.Fatal("failed turns recorded")
	}
	if code, _ := call(t, h, "POST", "/v1/messages", key, askBody(id, "ok", false)); code != 200 {
		t.Fatal("recovery")
	}
}

func TestManagedLimitsAndMedia(t *testing.T) {
	s, h := managedFixture(t)
	s.pool.limit = 1
	id, key := managedChat(t, h)
	img := object{"type": "image_url", "image_url": object{"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(jpeg)}}
	code, out := call(t, h, "POST", "/v1/chat/completions", key, askBody(id, []object{img, {"type": "text", "text": "image"}}, false))
	if code != 200 || !strings.Contains(fmt.Sprint(out), "image 1 --session-id 2") {
		t.Fatalf("image %d %v", code, out)
	}
	other, second := managedChat(t, h)
	pdf := object{"type": "document", "source": object{"type": "base64", "media_type": "application/pdf", "data": base64.StdEncoding.EncodeToString([]byte("%PDF-1.4"))}}
	code, out = call(t, h, "POST", "/v1/messages", second, askBody(other, []object{pdf}, false))
	if code != 200 || !strings.Contains(fmt.Sprint(out), "document.pdf") || s.pool.status(id) != "closed" {
		t.Fatalf("file %d %v", code, out)
	}
	if code, _ := call(t, h, "POST", "/v1/messages", second, askBody(other, []object{img, pdf}, false)); code != 400 {
		t.Fatal("mixed media accepted")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	w, err := s.pool.take(ctx, other)
	if err != nil || w == nil {
		t.Fatal(err)
	}
	defer s.pool.put(w)
	if _, err = s.pool.take(ctx, id); err != context.DeadlineExceeded {
		t.Fatal("worker limit exceeded")
	}
}

func TestManagedOpenAIStream(t *testing.T) {
	_, h := managedFixture(t)
	body := askBody("", "stream", true)
	body["stream_options"] = object{"include_usage": true}
	raw, _ := json.Marshal(body)
	req := httptest.NewRequest("POST", "/v1/chat/completions", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer secret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	sid, key := rec.Header().Get("X-Session-Id"), rec.Header().Get("X-Session-Key")
	if rec.Code != 200 || sid == "" || key == "" || strings.Contains(rec.Body.String(), key) {
		t.Fatal("expected scoped headers")
	}
	var text string
	var usage, finished bool
	for _, line := range strings.Split(strings.TrimSpace(rec.Body.String()), "\n\n") {
		if line == "data: [DONE]" {
			finished = true
			continue
		}
		var chunk struct {
			ID      string
			Session string `json:"session_id"`
			Choices []struct{ Delta struct{ Content string } }
			Usage   struct {
				Total int `json:"total_tokens"`
			}
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &chunk) != nil || chunk.ID != rec.Header().Get("X-Request-Id") || chunk.Session != sid {
			t.Fatal(line)
		}
		if len(chunk.Choices) == 1 {
			text += chunk.Choices[0].Delta.Content
		}
		if chunk.Usage.Total == 11 {
			usage = true
		}
	}
	if !finished || !usage || text != "stream 1 --session-id 1" {
		t.Fatal(rec.Body.String())
	}
	for _, sessionID := range []string{"", newUUID()} {
		raw, _ = json.Marshal(askBody(sessionID, "next", false))
		req = httptest.NewRequest("POST", "/v1/messages", bytes.NewReader(raw))
		req.Header.Set("X-Api-Key", key)
		req.Header.Set("X-Session-Id", sid)
		rec = httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if (sessionID == "" && rec.Code != 200) || (sessionID != "" && rec.Code != 400) || rec.Header().Get("X-Session-Key") != "" || strings.Contains(rec.Body.String(), key) {
			t.Fatalf("bad session header behavior, HTTP %d", rec.Code)
		}
	}
}

func TestManagedIdleAndDisconnect(t *testing.T) {
	s, h := managedFixture(t)
	s.pool.idle = 40 * time.Millisecond
	id, key := managedChat(t, h)
	path := "/sessions/" + id
	code, res := call(t, h, "POST", path+"/resume", key, nil)
	if code != 200 || res["status"] != "open" {
		t.Fatal(res)
	}
	waitClosed := func() {
		t.Helper()
		until := time.Now().Add(4 * time.Second)
		for time.Now().Before(until) {
			s.pool.mu.Lock()
			closed := s.pool.slots == 0 && len(s.pool.gates) == 0
			s.pool.mu.Unlock()
			if closed {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("session did not close")
	}
	waitClosed()
	ts := httptest.NewServer(h)
	defer ts.Close()
	r := streamRequest(t, ts.URL, id, key)
	r.Body.Close()
	waitClosed()
	if history, err := s.history(id); err != nil || len(history) != 0 {
		t.Fatal("cancelled stream saved")
	}
}

func TestManagedValidation(t *testing.T) {
	_, h := managedFixture(t)
	for _, input := range []object{
		{"model": "--help", "messages": []object{{"role": "user", "content": "bad"}}},
		{"messages": []object{{"role": "assistant", "content": "bad"}}},
		{"tools": []any{}},
		askBody("", []object{{"type": "image_url", "image_url": object{"url": "https://example.com/image.jpg"}}}, false),
	} {
		if code, _ := call(t, h, "POST", "/v1/chat/completions", "secret", input); code != 400 {
			t.Fatalf("bad input: %d", code)
		}
	}
	if code, out := call(t, h, "GET", "/v1/models", "secret", nil); code != 200 || len(out["data"].([]any)) != 3 {
		t.Fatal("models")
	}
	if code, out := call(t, h, "GET", "/sessions", "secret", nil); code != 200 || len(out["data"].([]any)) != 0 {
		t.Fatal("invalid input created sessions")
	}
}

func TestManagedRevokeActive(t *testing.T) {
	s, h := managedFixture(t)
	ts := httptest.NewServer(h)
	defer ts.Close()
	id, key := managedChat(t, h)
	r := streamRequest(t, ts.URL, id, key)
	defer r.Body.Close()
	if _, err := sessionKeyCommand(s.db, []string{"revoke", id}); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(r.Body)
	if err != nil || !bytes.Contains(data, []byte("event: error")) {
		t.Fatalf("expected interruption, got %s %v", data, err)
	}
	if code, _ := call(t, h, "GET", "/sessions/"+id, key, nil); code != 404 {
		t.Fatal("revoked session still accessible")
	}
}
