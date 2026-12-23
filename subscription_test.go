package main

import (
	"bytes"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/andrea-barbato/agents-api-bridge/internal/claudecmd"
)

func subscriptionFixture(t *testing.T) (string, string) {
	t.Helper()
	home := t.TempDir()
	old := homeDir
	homeDir = func() string { return home }
	t.Cleanup(func() { homeDir = old })
	bin := filepath.Join(home, ".local/bin")
	os.MkdirAll(bin, 0o700)
	path := filepath.Join(bin, "claude-account")
	os.WriteFile(path, []byte("#!/bin/sh\n[ \"$1\" = list ] || exit 1\nprintf '%s\\n' claude0 claude1\n"), 0o700)
	t.Setenv("PATH", bin)
	oldClaude := findClaude
	findClaude = func(string) string { return "/native/claude" }
	t.Cleanup(func() { findClaude = oldClaude })
	return home, path
}

func TestSubscriptionCLIWithoutBridgeSetupAndGlobalSelection(t *testing.T) {
	home, _ := subscriptionFixture(t)
	var out, stderr bytes.Buffer
	if code := cli([]string{"subscription"}, nil, &out, &stderr); code != 0 || !strings.Contains(out.String(), "claude1") {
		t.Fatalf("%d %s %s", code, &out, &stderr)
	}
	out.Reset()
	if code := cli([]string{"subscription", "claude", "claude1"}, nil, &out, &stderr); code != 0 {
		t.Fatalf("%d %s", code, &stderr)
	}
	name, _ := claudecmd.Current(home)
	if name != "claude1" {
		t.Fatalf("selected %q", name)
	}
	if code := cli([]string{"subscription", "claude", "missing"}, nil, &out, &stderr); code == 0 {
		t.Fatal("accepted missing account")
	}
	name, _ = claudecmd.Current(home)
	if name != "claude1" {
		t.Fatal("selection changed on error")
	}
	if code := cli([]string{"subscription", "claude", "--default"}, nil, &out, &stderr); code != 0 {
		t.Fatalf("%d %s", code, &stderr)
	}
	name, _ = claudecmd.Current(home)
	if name != "" {
		t.Fatal("default not restored")
	}
}

func TestSubscriptionAPIAuthenticationAndValidation(t *testing.T) {
	config, db := fixture(t)
	home, _ := subscriptionFixture(t)
	h := (&server{config: config, db: db}).handler()
	for _, token := range []string{"", "wrong"} {
		if code, _ := call(t, h, "POST", "/subscription", token, map[string]string{"agent": "claude", "account": "claude1"}); code != http.StatusUnauthorized {
			t.Fatalf("auth: %d", code)
		}
	}
	name, _ := claudecmd.Current(home)
	if name != "" {
		t.Fatal("unauthenticated change")
	}
	if code, out := call(t, h, "GET", "/subscription", "secret", nil); code != http.StatusOK || out["agent"] != "claude" {
		t.Fatalf("list: %d %v", code, out)
	}
	if code, out := call(t, h, "POST", "/subscription", "secret", map[string]string{"agent": "claude", "account": "claude1"}); code != http.StatusOK || out["selected"] != "claude1" {
		t.Fatalf("select: %d %v", code, out)
	}
	for _, body := range []map[string]string{
		{"agent": "codex", "account": "claude0"},
		{"agent": "claude", "account": "../token"},
		{"agent": "claude", "account": "add"},
		{"agent": "claude", "account": "missing"},
		{"agent": "claude"},
	} {
		if code, _ := call(t, h, "POST", "/subscription", "secret", body); code != http.StatusBadRequest {
			t.Fatalf("invalid input: %d", code)
		}
		name, _ = claudecmd.Current(home)
		if name != "claude1" {
			t.Fatal("invalid request changed subscription")
		}
	}
}

func TestSubscriptionWakeUsesChosenAccountAndKeepsOpenSession(t *testing.T) {
	config, _ := fixture(t)
	home, launcher := subscriptionFixture(t)
	config.ClaudeHome = filepath.Join(home, ".claude")
	if err := selectSubscription("claude", "claude1"); err != nil {
		t.Fatal(err)
	}
	record := filepath.Join(home, "tmux-args")
	tmux := filepath.Join(home, "tmux")
	os.WriteFile(tmux, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" >> '"+record+"'\n"), 0o700)
	old := findTmux
	findTmux = func() string { return tmux }
	t.Cleanup(func() { findTmux = old })
	if result := wake(config, testSession); !strings.Contains(result, "started in tmux") {
		t.Fatal(result)
	}
	data, _ := os.ReadFile(record)
	if !strings.Contains(string(data), launcher+"\nclaude1\n--session-id\n"+testSession) {
		t.Fatalf("launch arguments: %s", data)
	}
	transcript := filepath.Join(config.ClaudeHome, "projects", "test", testSession+".jsonl")
	os.MkdirAll(filepath.Dir(transcript), 0o700)
	os.WriteFile(transcript, []byte("{}\n"), 0o600)
	os.Remove(record)
	wake(config, testSession)
	data, _ = os.ReadFile(record)
	if !strings.Contains(string(data), launcher+"\nclaude1\n--resume\n"+testSession) {
		t.Fatalf("resume arguments: %s", data)
	}
	os.Remove(record)
	liveSessionFn = func(string, string) *process { return &process{Status: "busy"} }
	if result := wake(config, testSession); !strings.Contains(result, "already open") {
		t.Fatal(result)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatal("restarted live session")
	}
	liveSessionFn = func(string, string) *process { return nil }
	os.Remove(launcher)
	if result := wake(config, testSession); !strings.Contains(result, "subscription unavailable") {
		t.Fatal(result)
	}
	if _, err := os.Stat(record); !os.IsNotExist(err) {
		t.Fatal("fallback to native Claude")
	}
}
