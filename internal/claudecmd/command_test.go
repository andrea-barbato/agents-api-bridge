package claudecmd

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T, output string) string {
	t.Helper()
	home := t.TempDir()
	bin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "claude-account"), []byte("#!/bin/sh\n[ \"$1\" = list ] || exit 1\nprintf '%s' '"+output+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	return home
}

func TestRegisteredNamesAndLiteralArgv(t *testing.T) {
	home := fixture(t, "claude1\nclaude0\nwork_account\nclaude1\n")
	names, err := List(home)
	if err != nil || strings.Join(names, ",") != "claude0,claude1,work_account" {
		t.Fatalf("%v %v", names, err)
	}
	argv, err := Resolve("work_account", home, "/native/claude")
	if err != nil || len(argv) != 2 || argv[0] != filepath.Join(home, ".local/bin/claude-account") || argv[1] != "work_account" {
		t.Fatalf("%v %v", argv, err)
	}
}

func TestPersistenceSharedByIndependentReadersAndReset(t *testing.T) {
	home := fixture(t, "claude0\nclaude1\n")
	if err := Select("claude1", home, "/native/claude"); err != nil {
		t.Fatal(err)
	}
	selected, err := Current(home)
	if err != nil || selected != "claude1" {
		t.Fatalf("%q %v", selected, err)
	}
	argv, err := Selected(home, "/native/claude")
	if err != nil || argv[1] != "claude1" {
		t.Fatalf("%v %v", argv, err)
	}
	info, _ := os.Stat(selectionPath(home))
	if info.Mode().Perm() != 0o600 {
		t.Fatal("selection permissions")
	}
	if err := Select("", home, "/native/claude"); err != nil {
		t.Fatal(err)
	}
	argv, err = Selected(home, "/native/claude")
	if err != nil || len(argv) != 1 || argv[0] != "/native/claude" {
		t.Fatalf("%v %v", argv, err)
	}
}

func TestInvalidOrMissingAccountDoesNotChangePreviousChoice(t *testing.T) {
	home := fixture(t, "claude0\n")
	if err := Select("claude0", home, "/native/claude"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"missing", "add", "list", "../token", "x;touch marker", "$(id)", strings.Repeat("a", 49)} {
		if err := Select(name, home, "/native/claude"); err == nil {
			t.Fatalf("accepted %q", name)
		}
		if current, _ := Current(home); current != "claude0" {
			t.Fatal("previous choice lost")
		}
	}
}

func TestRemovedAccountAndCorruptSelectionNeverFallBack(t *testing.T) {
	home := fixture(t, "claude0\n")
	if err := Select("claude0", home, "/native/claude"); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(home, ".local/bin/claude-account"))
	if argv, err := Selected(home, "/native/claude"); err == nil || len(argv) != 0 {
		t.Fatalf("fallback: %v %v", argv, err)
	}
	os.WriteFile(selectionPath(home), []byte("../../bad"), 0o600)
	if _, err := Selected(home, "/native/claude"); err == nil {
		t.Fatal("accepted corrupt selection")
	}
}

func TestSymlinkAndPublicDirectoryRejected(t *testing.T) {
	home := fixture(t, "claude0\n")
	if err := Select("claude0", home, "/native/claude"); err != nil {
		t.Fatal(err)
	}
	path := selectionPath(home)
	os.Remove(path)
	os.Symlink(filepath.Join(home, "target"), path)
	if _, err := Current(home); err == nil {
		t.Fatal("followed symlink")
	}
	os.Chmod(filepath.Dir(path), 0o755)
	if err := Select("claude0", home, "/native/claude"); err == nil {
		t.Fatal("public directory")
	}
}

func TestMalformedOrFailedListingDoesNotExposeOutput(t *testing.T) {
	home := fixture(t, "secret-value-not-a-name-because-it-is-longer-than-forty-eight-characters\n")
	if names, err := List(home); err == nil || strings.Contains(err.Error(), "secret-value") || len(names) != 0 {
		t.Fatalf("unsafe response: %v %v", names, err)
	}
	os.WriteFile(filepath.Join(home, ".local/bin/claude-account"), []byte("#!/bin/sh\necho secret-value >&2\nexit 1\n"), 0o700)
	if _, err := List(home); err == nil || strings.Contains(err.Error(), "secret-value") {
		t.Fatalf("unsafe error: %v", err)
	}
}

func TestNoSelectionPreservesNormalClaudeWithoutLauncher(t *testing.T) {
	home := t.TempDir()
	t.Setenv("PATH", home)
	argv, err := Selected(home, "/native/claude")
	if err != nil || len(argv) != 1 || argv[0] != "/native/claude" {
		t.Fatalf("%v %v", argv, err)
	}
}
