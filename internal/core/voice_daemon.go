package core

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	macLaunchAgentLabel = "ru.nearic.voice-bridge"
	linuxSystemdUnit    = "nearic-voice-bridge.service"
)

func voiceBridgePidPath() (string, error) {
	dir, err := privateRouteDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "voice-bridge.pid"), nil
}

func voiceBridgeStampPath() (string, error) {
	dir, err := privateRouteDirectory()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "voice-bridge.stamp"), nil
}

var buildVersion = "dev"

// SetBuildVersion is called once at startup, before starting any goroutines.
func SetBuildVersion(version string) {
	buildVersion = strings.TrimSpace(version)
	if buildVersion == "" || buildVersion == "development" {
		buildVersion = "dev"
	}
}

func BuildVersion() string { return buildVersion }

type voiceBridgeStamp struct {
	Version string `json:"version"`
	Path    string `json:"path"`
	Size    int64  `json:"size"`
	Mtime   int64  `json:"mtime"`
}

func voiceBridgeExecutableStamp(exePath string) (voiceBridgeStamp, error) {
	resolved, err := filepath.EvalSymlinks(exePath)
	if err != nil {
		if resolved, err = filepath.Abs(exePath); err != nil {
			return voiceBridgeStamp{}, err
		}
	}
	info, err := os.Stat(resolved)
	if err != nil {
		return voiceBridgeStamp{}, err
	}
	return voiceBridgeStamp{
		Version: BuildVersion(), Path: resolved, Size: info.Size(), Mtime: info.ModTime().UnixNano(),
	}, nil
}

func readVoiceBridgePID() int {
	path, err := voiceBridgePidPath()
	if err != nil {
		return 0
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return 0
	}
	return pid
}

// WriteVoiceBridgePID records the running daemon PID and executable stamp inside the private connector profile.
func WriteVoiceBridgePID() {
	path, err := voiceBridgePidPath()
	if err != nil {
		return
	}
	if stampPath, serr := voiceBridgeStampPath(); serr == nil {
		_ = os.Remove(stampPath)
		if exe, eerr := os.Executable(); eerr == nil {
			if stamp, terr := voiceBridgeExecutableStamp(exe); terr == nil {
				if data, err := json.Marshal(stamp); err == nil {
					_ = os.WriteFile(stampPath, append(data, '\n'), 0600)
				}
			}
		}
	}
	_ = os.WriteFile(path, []byte(strconv.Itoa(os.Getpid())+"\n"), 0600)
}

// ClearVoiceBridgePID removes the daemon PID and stamp files if they belong to the current process.
func ClearVoiceBridgePID() {
	clearVoiceBridgePIDFiles(os.Getpid())
}

// clearVoiceBridgePIDFiles removes the PID and stamp only while the PID file still names pid,
// so a replacement daemon that has already registered itself keeps its records.
func clearVoiceBridgePIDFiles(pid int) {
	path, err := voiceBridgePidPath()
	if err != nil {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil || strings.TrimSpace(string(raw)) != strconv.Itoa(pid) {
		return
	}
	if stampPath, serr := voiceBridgeStampPath(); serr == nil {
		_ = os.Remove(stampPath)
	}
	_ = os.Remove(path)
}

func runningVoiceBridgeStamp() voiceBridgeStamp {
	path, err := voiceBridgeStampPath()
	if err != nil {
		return voiceBridgeStamp{}
	}
	var stamp voiceBridgeStamp
	raw, err := os.ReadFile(path)
	if err != nil || json.Unmarshal(raw, &stamp) != nil {
		// Older releases wrote a tab-separated executable stamp, or only a PID.
		return voiceBridgeStamp{}
	}
	return stamp
}

func isRunningVoiceBridgeCurrent(exe string) bool {
	want, err := voiceBridgeExecutableStamp(exe)
	return err == nil && runningVoiceBridgeStamp() == want
}

// Preview suffixes identify commits and have no chronological ordering.
func parseBridgeVersion(version string) (numbers [3]uint64, preview, ok bool) {
	version = strings.TrimPrefix(strings.TrimPrefix(version, "runtime-v"), "v")
	base, suffix, preview := strings.Cut(version, "-")
	parts := strings.Split(base, ".")
	if len(parts) != len(numbers) || (preview && !strings.HasPrefix(suffix, "preview")) {
		return numbers, false, false
	}
	for i, part := range parts {
		n, err := strconv.ParseUint(part, 10, 64)
		if err != nil {
			return numbers, false, false
		}
		numbers[i] = n
	}
	return numbers, preview, true
}

func (current voiceBridgeStamp) shouldReplace(running voiceBridgeStamp) bool {
	if running.Version == "" {
		return true
	}
	if current == running {
		return false
	}
	cur, curPreview, curOK := parseBridgeVersion(current.Version)
	old, oldPreview, oldOK := parseBridgeVersion(running.Version)
	if curOK && oldOK {
		if order := slices.Compare(cur[:], old[:]); order != 0 {
			return order > 0
		}
		if curPreview != oldPreview {
			return oldPreview
		}
		if !curPreview {
			// Side-by-side copies of one release are interchangeable.
			return false
		}
	}
	// For previews of one release and unversioned development builds, compare
	// against the file at daemon startup, even if it was replaced in place.
	if _, err := os.Stat(running.Path); os.IsNotExist(err) {
		return true
	}
	return current.Mtime >= running.Mtime
}

// IsVoiceBridgeDaemonRunning probes the exclusive profile flock without disturbing any running daemon.
func IsVoiceBridgeDaemonRunning(platform string) bool {
	dir, err := privateRouteDirectory()
	if err != nil {
		return false
	}
	norm := normalizePlatformKey(platform)
	names := []string{"voice-bridge"}
	if norm != "" && norm != "auto" {
		names = append(names, "voice-bridge-"+norm)
	} else {
		names = append(names, "voice-bridge-codex", "voice-bridge-claude")
	}
	for _, name := range names {
		lockPath := filepath.Join(dir, name+".lock")
		f, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
		if err != nil {
			continue
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err != nil {
			_ = f.Close()
			return true
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
	return false
}

func resolveAutoBridgeExecutable(explicitExe string) string {
	if os.Getenv("NEARIC_DISABLE_AUTO_BRIDGE") == "1" {
		return ""
	}
	exe := strings.TrimSpace(explicitExe)
	if exe == "" {
		exe = strings.TrimSpace(os.Getenv("NEARIC_BRIDGE_EXECUTABLE"))
	}
	if exe == "" {
		resolved, err := os.Executable()
		if err != nil {
			return ""
		}
		exe = resolved
	}
	// Implicit test binaries must never become a daemon; tests pass an explicit executable instead.
	if strings.TrimSpace(explicitExe) == "" && strings.HasSuffix(exe, ".test") {
		return ""
	}
	return exe
}

func xmlEscape(s string) string {
	r := strings.NewReplacer(
		"&", "&amp;",
		"<", "&lt;",
		">", "&gt;",
		"\"", "&quot;",
		"'", "&apos;",
	)
	return r.Replace(s)
}

func macLaunchAgentPath() string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, "Library", "LaunchAgents", macLaunchAgentLabel+".plist")
}

func linuxSystemdUserUnitPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(xdg, "systemd", "user", linuxSystemdUnit)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".config", "systemd", "user", linuxSystemdUnit)
}

// VoiceBridgePath preserves installer precedence and supplies common CLI locations
// for LaunchAgents and app-server children started with a minimal environment.
func VoiceBridgePath() string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/bin:/bin:/usr/sbin:/sbin"
	}
	dirs := filepath.SplitList(path)
	for _, dir := range []string{"/opt/homebrew/bin", "/usr/local/bin"} {
		if !slices.Contains(dirs, dir) {
			path += ":" + dir
		}
	}
	return path
}

var bridgeEnvKeys = []string{"PATH", "NEARIC_CODEX_BIN", "NEARIC_CODEX_APP_SERVER_URL",
	"NEARIC_ORIGIN", "NEARIC_INSTALL", "NEARIC_CA_FILE", "CODEX_HOME", "CLAUDE_CONFIG_DIR"}

func renderVoiceLaunchAgent(exePath string) string {
	var envBlock strings.Builder
	envBlock.WriteString("  <key>EnvironmentVariables</key>\n  <dict>\n")
	for _, key := range bridgeEnvKeys {
		value := os.Getenv(key)
		if key == "PATH" {
			value = VoiceBridgePath()
		}
		if strings.TrimSpace(value) != "" {
			fmt.Fprintf(&envBlock, "    <key>%s</key>\n    <string>%s</string>\n", key, xmlEscape(value))
		}
	}
	envBlock.WriteString("  </dict>\n")
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key>
  <string>%s</string>
  <key>ProgramArguments</key>
  <array>
    <string>%s</string>
    <string>voice-bridge</string>
    <string>--daemon</string>
    <string>--auto-exit</string>
  </array>
  <key>RunAtLoad</key>
  <true/>
  <key>KeepAlive</key>
  <dict>
    <key>SuccessfulExit</key>
    <false/>
  </dict>
%s</dict>
</plist>
`, xmlEscape(macLaunchAgentLabel), xmlEscape(exePath), envBlock.String())
}

func renderVoiceSystemdUnit(exePath string) string {
	// Environment= parses C escapes and expands systemd % specifiers.
	escape := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "%", "%%", "\r", `\r`, "\n", `\n`)
	var envLines strings.Builder
	for _, key := range bridgeEnvKeys {
		if value := os.Getenv(key); strings.TrimSpace(value) != "" {
			fmt.Fprintf(&envLines, "Environment=\"%s=%s\"\n", key, escape.Replace(value))
		}
	}
	return fmt.Sprintf(`[Unit]
Description=Nearic Live Agent Bridge
After=network-online.target

[Service]
Type=simple
ExecStart="%s" voice-bridge --daemon --auto-exit
Restart=on-failure
RestartSec=3
%s
[Install]
WantedBy=default.target
`, escape.Replace(exePath), envLines.String())
}

// InstallVoiceBridgeAutostart registers user-level OS autostart so the daemon recovers across sleep/reboot
// while >= 1 bound sessions exist on this machine. On clean 0-session exit (status 0), the OS does not respawn it.
func InstallVoiceBridgeAutostart(exePath string) {
	if os.Getenv("NEARIC_NO_OS_AUTOSTART") == "1" || exePath == "" {
		return
	}
	switch runtime.GOOS {
	case "darwin":
		plistPath := macLaunchAgentPath()
		if plistPath == "" {
			return
		}
		_ = os.MkdirAll(filepath.Dir(plistPath), 0700)
		_ = os.WriteFile(plistPath, []byte(renderVoiceLaunchAgent(exePath)), 0600)

	case "linux":
		unitPath := linuxSystemdUserUnitPath()
		if unitPath == "" {
			return
		}
		_ = os.MkdirAll(filepath.Dir(unitPath), 0700)
		_ = os.WriteFile(unitPath, []byte(renderVoiceSystemdUnit(exePath)), 0600)
		if os.Getenv("XDG_RUNTIME_DIR") != "" {
			cctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
			defer cancel()
			_ = exec.CommandContext(cctx, "systemctl", "--user", "daemon-reload").Run()
			_ = exec.CommandContext(cctx, "systemctl", "--user", "enable", linuxSystemdUnit).Run()
		}
	}
}

// UninstallVoiceBridgeAutostart removes user-level OS autostart when 0 bound sessions remain on this machine.
func UninstallVoiceBridgeAutostart() {
	if os.Getenv("NEARIC_NO_OS_AUTOSTART") == "1" {
		return
	}
	switch runtime.GOOS {
	case "darwin":
		if plistPath := macLaunchAgentPath(); plistPath != "" {
			_ = os.Remove(plistPath)
		}
	case "linux":
		if unitPath := linuxSystemdUserUnitPath(); unitPath != "" {
			if os.Getenv("XDG_RUNTIME_DIR") != "" {
				cctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				defer cancel()
				_ = exec.CommandContext(cctx, "systemctl", "--user", "disable", linuxSystemdUnit).Run()
			}
			_ = os.Remove(unitPath)
		}
	}
}

// voiceBridgeReplaceWait bounds how long a caller waits for a stale daemon to release the profile lock.
const voiceBridgeReplaceWait = 3 * time.Second

// StartVoiceBridgeBackground starts the bridge if absent or upgrades an older daemon.
func StartVoiceBridgeBackground(explicitExe string) error {
	return ensureVoiceBridge(explicitExe, false)
}

// UpgradeVoiceBridgeIfRunning never starts an absent daemon and is silent on MCP stdio.
func UpgradeVoiceBridgeIfRunning(explicitExe string) error {
	return ensureVoiceBridge(explicitExe, true)
}

func ensureVoiceBridge(explicitExe string, onlyIfRunning bool) error {
	exe := resolveAutoBridgeExecutable(explicitExe)
	if exe == "" {
		return nil
	}
	if IsVoiceBridgeDaemonRunning("auto") {
		current, err := voiceBridgeExecutableStamp(exe)
		if err != nil {
			return err
		}
		running := runningVoiceBridgeStamp()
		if !current.shouldReplace(running) {
			// An older CLI must not downgrade autostart on the next reboot either.
			if !onlyIfRunning && current == running {
				InstallVoiceBridgeAutostart(exe)
			}
			return nil
		}
		if !replaceRunningVoiceBridge(exe) {
			return nil
		}
	} else if onlyIfRunning {
		return nil
	}
	InstallVoiceBridgeAutostart(exe)
	return spawnVoiceBridgeDaemon(exe)
}

// replaceRunningVoiceBridge stops the registered stale daemon and reports whether the profile lock is free
// for a daemon from exe. It never signals a daemon without a PID record, so an orphan keeps running.
func replaceRunningVoiceBridge(exe string) bool {
	if pid := readVoiceBridgePID(); pid <= 1 || pid == os.Getpid() {
		return false
	}
	StopVoiceBridgeDaemon()
	deadline := time.Now().Add(voiceBridgeReplaceWait)
	for IsVoiceBridgeDaemonRunning("auto") {
		// A concurrent caller may already have started the current daemon.
		if isRunningVoiceBridgeCurrent(exe) || time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
	return true
}

func spawnVoiceBridgeDaemon(exe string) error {
	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	defer devNull.Close()

	cmd := exec.Command(exe, "voice-bridge", "--daemon", "--auto-exit")
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	_ = cmd.Process.Release()
	return nil
}

// StopVoiceBridgeDaemon removes OS autostart and terminates any running background daemon for this profile.
func StopVoiceBridgeDaemon() {
	UninstallVoiceBridgeAutostart()
	ClearVoiceBridgeIPC()
	path, err := voiceBridgePidPath()
	if err != nil {
		return
	}
	stampPath, err := voiceBridgeStampPath()
	if err != nil {
		return
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		_ = os.Remove(stampPath)
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 1 || pid == os.Getpid() {
		_ = os.Remove(stampPath)
		_ = os.Remove(path)
		return
	}
	if IsVoiceBridgeDaemonRunning("auto") {
		if proc, err := os.FindProcess(pid); err == nil {
			_ = proc.Signal(syscall.SIGTERM)
			for i := 0; i < 40; i++ {
				if !IsVoiceBridgeDaemonRunning("auto") {
					break
				}
				time.Sleep(20 * time.Millisecond)
			}
		}
	}
	clearVoiceBridgePIDFiles(pid)
}
