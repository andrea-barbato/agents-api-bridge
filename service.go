package main

// The API as a per-user background service: systemd --user on Linux, a launchd agent on macOS.

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// instance: "claude-app-bridge" for the default state folder, "claude-app-bridge-<folder name>" for others,
// so several instances (one per agent) run side by side.
func instance(dir string) string {
	if filepath.Clean(dir) == filepath.Clean(defaultDir()) {
		return "claude-app-bridge"
	}
	return "claude-app-bridge-" + windowName(filepath.Base(dir))
}

func unitName(dir string) string    { return instance(dir) + ".service" }
func launchLabel(dir string) string { return "local." + instance(dir) }
func unitPath(dir string) string {
	return filepath.Join(homeDir(), ".config", "systemd", "user", unitName(dir))
}
func plistPath(dir string) string {
	return filepath.Join(homeDir(), "Library", "LaunchAgents", launchLabel(dir)+".plist")
}

// unitQuote: ExecStart is parsed by systemd, not a shell; specifiers and variables are neutralized.
func unitQuote(value string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, `%`, `%%`, `$`, `$$`)
	return `"` + r.Replace(value) + `"`
}

func xmlEscape(value string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;").Replace(value)
}

func systemctl(args ...string) runResult {
	return run(30*time.Second, append([]string{"systemctl", "--user"}, args...)...)
}

// installService writes the service definition and (re)starts it. PATH is the one setup runs with: the
// service starts claude and tmux for POST /wake.
func installService(executable, dir string) (string, error) {
	path := os.Getenv("PATH")
	unitName, launchLabel, unitPath, plistPath := unitName(dir), launchLabel(dir), unitPath(dir), plistPath(dir)
	if runtime.GOOS == "darwin" {
		plist := `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>` + launchLabel + `</string>
  <key>ProgramArguments</key><array><string>` + xmlEscape(executable) + `</string><string>serve</string><string>--dir</string><string>` + xmlEscape(dir) + `</string></array>
  <key>EnvironmentVariables</key><dict><key>PATH</key><string>` + xmlEscape(path) + `</string></dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><true/>
  <key>StandardOutPath</key><string>` + xmlEscape(filepath.Join(dir, "service.log")) + `</string>
  <key>StandardErrorPath</key><string>` + xmlEscape(filepath.Join(dir, "service.log")) + `</string>
</dict></plist>
`
		if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(plistPath, []byte(plist), 0o644); err != nil {
			return "", err
		}
		domain := "gui/" + strconv.Itoa(os.Getuid())
		shortRun("launchctl", "bootout", domain+"/"+launchLabel)
		if run(30*time.Second, "launchctl", "bootstrap", domain, plistPath).code != 0 {
			return "", errorf("launchctl bootstrap failed: see %s", plistPath)
		}
		return "launchd agent " + launchLabel + " (log: " + filepath.Join(dir, "service.log") + ")", nil
	}
	unit := "[Unit]\nDescription=agents-api-bridge: HTTP API from your apps to a Claude Code session\n\n" +
		"[Service]\nExecStart=" + unitQuote(executable) + " serve --dir " + unitQuote(dir) + "\n" +
		"Environment=" + unitQuote("PATH="+path) + "\nRestart=on-failure\nRestartSec=3\n\n" +
		"[Install]\nWantedBy=default.target\n"
	if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(unitPath, []byte(unit), 0o644); err != nil {
		return "", err
	}
	systemctl("daemon-reload")
	systemctl("enable", unitName)
	if systemctl("restart", unitName).code != 0 {
		return "", errorf("systemctl --user restart %s failed: journalctl --user -u %s", unitName, unitName)
	}
	return "systemd --user " + unitName + " (log: journalctl --user -u " + unitName + ")", nil
}

func removeService(dir string) {
	unitName, launchLabel, unitPath, plistPath := unitName(dir), launchLabel(dir), unitPath(dir), plistPath(dir)
	if runtime.GOOS == "darwin" {
		shortRun("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+launchLabel)
		os.Remove(plistPath)
		return
	}
	systemctl("disable", "--now", unitName)
	os.Remove(unitPath)
	systemctl("daemon-reload")
}

func serviceState(dir string) string {
	unitName, launchLabel := unitName(dir), launchLabel(dir)
	if runtime.GOOS == "darwin" {
		if shortRun("launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/"+launchLabel).code == 0 {
			return "loaded"
		}
		return "not loaded"
	}
	return strings.TrimSpace(systemctl("is-active", unitName).stdout)
}
