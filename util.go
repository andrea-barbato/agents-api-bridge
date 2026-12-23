package main

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode"
)

func sprintf(format string, args ...any) string { return fmt.Sprintf(format, args...) }

// lockFile takes an exclusive flock without waiting; release() frees it.
func lockFile(path string) (release func(), err error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		file.Close()
		return nil, err
	}
	return func() { file.Close() }, nil
}

// heldBy reports whether a process holds a flock on path (never creates the file).
func heldBy(path string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
	return false
}

// waiterRunning: a wait hook of this session holds its lock now.
func waiterRunning(dir, session string) bool {
	locks, _ := filepath.Glob(filepath.Join(dir, "wait-"+session+"-*.lock"))
	for _, path := range locks {
		if heldBy(path) {
			return true
		}
	}
	return false
}

// imageKind is the extension a file's first bytes prove: jpg, png or webp, "" for anything else.
func imageKind(head []byte) string {
	switch {
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return "jpg"
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "png"
	case len(head) >= 12 && bytes.Equal(head[:4], []byte("RIFF")) && bytes.Equal(head[8:12], []byte("WEBP")):
		return "webp"
	}
	return ""
}

// safeName: the app chooses the file name; keep plain characters, the extension and no leading dot.
func safeName(name string) string {
	var b strings.Builder
	for _, r := range name {
		if r < 128 && (unicode.IsLetter(r) || unicode.IsDigit(r) || r == '.' || r == '_' || r == '-') {
			b.WriteRune(r)
		} else {
			b.WriteRune('_')
		}
	}
	result := b.String()
	if len(result) > 80 {
		result = result[len(result)-80:]
	}
	if result = strings.TrimLeft(result, "."); result == "" {
		return "file"
	}
	return result
}

// label: the app's name goes into the model's input, plain characters only.
func label(value string, limit int) string {
	var b strings.Builder
	for _, r := range value {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" .,'-_", r) {
			b.WriteRune(r)
		}
	}
	result := []rune(strings.TrimSpace(b.String()))
	if len(result) > limit {
		result = result[:limit]
	}
	if text := strings.TrimSpace(string(result)); text != "" {
		return text
	}
	return "app"
}

// purgeMedia deletes the app's images and files older than keep.
func purgeMedia(dir string, keep time.Duration) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() && time.Since(info.ModTime()) > keep {
			os.Remove(filepath.Join(dir, entry.Name()))
		}
	}
}
