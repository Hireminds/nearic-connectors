package core

import (
	"context"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// fakeVoiceDaemonEnv turns a copy of this test binary into a minimal voice-bridge daemon that holds
// the profile lock and PID/stamp records exactly like `nearic voice-bridge --daemon --auto-exit`.
const fakeVoiceDaemonEnv = "NEARIC_TEST_FAKE_VOICE_DAEMON"

func TestMain(m *testing.M) {
	if os.Getenv(fakeVoiceDaemonEnv) == "1" && len(os.Args) > 1 && os.Args[1] == "voice-bridge" {
		os.Exit(runFakeVoiceBridgeDaemon())
	}
	os.Exit(m.Run())
}

func runFakeVoiceBridgeDaemon() int {
	SetBuildVersion(os.Getenv("NEARIC_TEST_DAEMON_VERSION"))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lock, err := AcquireVoiceBridgeLock("auto")
	if err != nil {
		return 0 // --auto-exit: another daemon already owns the profile.
	}
	defer lock.Close()
	WriteVoiceBridgePID()
	defer ClearVoiceBridgePID()
	if sid := os.Getenv("NEARIC_TEST_DAEMON_CLI_SESSION"); sid != "" {
		a, err := NewCLIVoiceAdapter()
		if err != nil {
			return 1
		}
		defer a.Close()
		a.SyncObservedBindings(ctx, []BindingTarget{{SessionID: sid, Platform: "portable"}}, func(PassiveKeyboardEvent) {})
	}
	<-ctx.Done()
	return 0
}

func setupVoiceDaemonProfile(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_RUNTIME_DIR", "")
	t.Setenv("NEARIC_NO_OS_AUTOSTART", "1")
	t.Setenv("NEARIC_DISABLE_AUTO_BRIDGE", "")
	t.Setenv("NEARIC_BRIDGE_EXECUTABLE", "")
	t.Setenv(fakeVoiceDaemonEnv, "1")
	t.Setenv("NEARIC_TEST_DAEMON_VERSION", "")
	t.Setenv("NEARIC_TEST_DAEMON_CLI_SESSION", "")
	// Registered after TempDir, so it runs first: detached daemons spawned by the code under test
	// must release their files before the profile directory is removed.
	t.Cleanup(func() { terminateRegisteredVoiceBridge(t) })
	return home
}

func terminateRegisteredVoiceBridge(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for IsVoiceBridgeDaemonRunning("auto") {
		if pid := readVoiceBridgePID(); pid > 1 && pid != os.Getpid() {
			sig := syscall.SIGTERM
			if time.Now().After(deadline) {
				sig = syscall.SIGKILL
			}
			_ = syscall.Kill(pid, sig)
		} else if time.Now().After(deadline) {
			t.Errorf("voice-bridge lock still held without a PID record")
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func copyTestExecutable(t *testing.T, dir, name string) string {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	src, err := os.Open(self)
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	path := filepath.Join(dir, name)
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		t.Fatal(err)
	}
	if err := dst.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

// startFakeVoiceBridge runs exe as a daemon owned by the test and waits until it is registered.
// The returned channel closes once the process has exited.
func startFakeVoiceBridge(t *testing.T, exe string) (int, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command(exe, "voice-bridge", "--daemon", "--auto-exit")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	})
	pid := cmd.Process.Pid
	waitForVoiceDaemon(t, "fake daemon registration", func() bool {
		return readVoiceBridgePID() == pid && IsVoiceBridgeDaemonRunning("auto")
	})
	return pid, done
}

func waitForVoiceDaemon(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func voiceBridgeStampFile(t *testing.T) string {
	t.Helper()
	path, err := voiceBridgeStampPath()
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func assertReplacedVoiceBridge(t *testing.T, oldPID int, oldDone <-chan struct{}, exe string) {
	t.Helper()
	select {
	case <-oldDone:
	case <-time.After(5 * time.Second):
		t.Fatal("stale daemon did not exit")
	}
	var newPID int
	waitForVoiceDaemon(t, "replacement daemon", func() bool {
		newPID = readVoiceBridgePID()
		return newPID > 1 && newPID != oldPID && IsVoiceBridgeDaemonRunning("auto") && isRunningVoiceBridgeCurrent(exe)
	})
	if err := syscall.Kill(newPID, 0); err != nil {
		t.Fatalf("replacement daemon %d is not alive: %v", newPID, err)
	}
}

func TestUpgradeVoiceBridgeIfRunningNeverStartsDaemon(t *testing.T) {
	home := setupVoiceDaemonProfile(t)
	exe := copyTestExecutable(t, home, "nearic")

	if err := UpgradeVoiceBridgeIfRunning(exe); err != nil {
		t.Fatal(err)
	}
	// Implicit test executables are never spawned.
	if err := StartVoiceBridgeBackground(""); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if IsVoiceBridgeDaemonRunning("auto") || readVoiceBridgePID() != 0 {
		t.Fatal("upgrade without a running daemon must not start one")
	}
	if _, err := os.Stat(voiceBridgeStampFile(t)); !os.IsNotExist(err) {
		t.Fatalf("unexpected stamp file: %v", err)
	}
}

func TestVoiceBridgeKeepsCurrentDaemon(t *testing.T) {
	home := setupVoiceDaemonProfile(t)
	exe := copyTestExecutable(t, home, "nearic")
	pid, done := startFakeVoiceBridge(t, exe)
	if !isRunningVoiceBridgeCurrent(exe) {
		t.Fatal("daemon stamp must match its executable")
	}

	if err := UpgradeVoiceBridgeIfRunning(exe); err != nil {
		t.Fatal(err)
	}
	if err := StartVoiceBridgeBackground(exe); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("current daemon was stopped")
	default:
	}
	if got := readVoiceBridgePID(); got != pid || !isRunningVoiceBridgeCurrent(exe) {
		t.Fatalf("current daemon replaced: pid %d, want %d", got, pid)
	}
}

func TestUpgradeVoiceBridgeReplacesLegacyDaemonWithoutStamp(t *testing.T) {
	home := setupVoiceDaemonProfile(t)
	exe := copyTestExecutable(t, home, "nearic")
	pid, done := startFakeVoiceBridge(t, exe)
	// Releases before stamps record only the PID.
	if err := os.Remove(voiceBridgeStampFile(t)); err != nil {
		t.Fatal(err)
	}
	if isRunningVoiceBridgeCurrent(exe) {
		t.Fatal("daemon without a stamp must be stale")
	}

	if err := UpgradeVoiceBridgeIfRunning(exe); err != nil {
		t.Fatal(err)
	}
	assertReplacedVoiceBridge(t, pid, done, exe)
}

func TestUpgradeVoiceBridgeReplacesDaemonFromOtherExecutable(t *testing.T) {
	home := setupVoiceDaemonProfile(t)
	oldExe := copyTestExecutable(t, home, "nearic-old")
	newExe := copyTestExecutable(t, home, "nearic-new")
	older := time.Now().Add(-time.Hour)
	if err := os.Chtimes(oldExe, older, older); err != nil {
		t.Fatal(err)
	}
	pid, done := startFakeVoiceBridge(t, oldExe)
	if isRunningVoiceBridgeCurrent(newExe) {
		t.Fatal("daemon from another executable must be stale")
	}

	if err := UpgradeVoiceBridgeIfRunning(newExe); err != nil {
		t.Fatal(err)
	}
	assertReplacedVoiceBridge(t, pid, done, newExe)
}

func TestUpgradeVoiceBridgeLeavesOrphanDaemonWithoutPID(t *testing.T) {
	home := setupVoiceDaemonProfile(t)
	oldExe := copyTestExecutable(t, home, "nearic-old")
	newExe := copyTestExecutable(t, home, "nearic-new")
	_, done := startFakeVoiceBridge(t, oldExe)
	pidPath, err := voiceBridgePidPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(pidPath); err != nil {
		t.Fatal(err)
	}

	start := time.Now()
	if err := UpgradeVoiceBridgeIfRunning(newExe); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("orphan check took %s", elapsed)
	}
	time.Sleep(300 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("orphan daemon without a PID record must not be signalled")
	default:
	}
	if !IsVoiceBridgeDaemonRunning("auto") || readVoiceBridgePID() != 0 {
		t.Fatal("no duplicate daemon may register while the orphan holds the lock")
	}
}

func TestCompareBridgeVersions(t *testing.T) {
	for _, tc := range []struct {
		newer, older string
		order        int
		ordered      bool
	}{
		{"0.5.3", "0.5.3-preview", 1, true},
		{"runtime-v0.5.3-rc.10", "v0.5.3-rc.2", 1, true},
		{"0.5.3-preview.gabc", "0.5.3-preview.gdef", 0, false},
		{"0.5.3+build.2", "v0.5.3", 0, true},
		{"dev", "0.5.3", 0, false},
	} {
		if n, ok := compareBridgeVersions(tc.newer, tc.older); n != tc.order || ok != tc.ordered {
			t.Errorf("compare(%q, %q) = (%d, %t)", tc.newer, tc.older, n, ok)
		}
		if n, ok := compareBridgeVersions(tc.older, tc.newer); n != -tc.order || ok != tc.ordered {
			t.Errorf("compare(%q, %q) = (%d, %t)", tc.older, tc.newer, n, ok)
		}
	}
}

func TestCallerExecutableStamp(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	link := filepath.Join(dir, "self")
	if err := os.Symlink(self, link); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("different build"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NEARIC_DISABLE_AUTO_BRIDGE", "")
	t.Setenv("NEARIC_BRIDGE_EXECUTABLE", other)
	for _, tc := range []struct{ exe, explicit, version string }{
		{self, "", BuildVersion()},
		{link, "", BuildVersion()},
		{resolveAutoBridgeExecutable(""), "", ""},
		{other, other, BuildVersion()},
	} {
		stamp, err := callerExecutableStamp(tc.exe, tc.explicit)
		if err != nil || stamp.Version != tc.version || stamp.Path == "" || stamp.Size == 0 {
			t.Errorf("stamp(%q, %q) = %+v, %v, want version %q", tc.exe, tc.explicit, stamp, err, tc.version)
		}
	}
}

func TestBridgeStampUpgradeOrder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "running")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		current, running string
		mtime            int64
		want             bool
	}{
		{"0.5.3", "", 1, true},
		{"0.5.3", "v0.5.3", 3, false},
		{"0.5.3-preview.gabc", "runtime-v0.5.3", 3, false},
		{"v0.5.3", "0.5.3-preview.gabc", 1, true},
		{"runtime-v0.5.10-preview.gabc", "0.5.9", 1, true},
		{"v0.5.9", "0.5.10-preview.gabc", 3, false},
		{"v0.10.0", "0.9.99", 1, true},
		{"1.0.0", "0.99.99", 1, true},
		{"0.5.2-preview.gzzz", "0.5.2-preview.gaaa", 1, false},
		{"0.5.2-preview.gaaa", "0.5.2-preview.gzzz", 2, false},
		{"0.5.2-preview.gzzz", "0.5.2-preview.gaaa", 2, false},
		{"0.5.3", "0.5.3-preview", 1, true},
		{"0.5.3-preview", "0.5.3", 3, false},
		{"0.5.2-preview.gaaa", "0.5.2-preview.gzzz", 3, true},
		{"dev", "dev", 1, false},
		{"dev", "dev", 3, true},
	} {
		running := voiceBridgeStamp{Path: path, Version: tc.running, Mtime: 2}
		current := voiceBridgeStamp{Path: "candidate", Version: tc.current, Mtime: tc.mtime}
		if got := current.shouldReplace(running); got != tc.want {
			t.Errorf("%s (mtime %d) over %s: replace=%t, want %t", tc.current, tc.mtime, tc.running, got, tc.want)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	current := voiceBridgeStamp{Version: "0.5.2-preview.gaaa", Mtime: 1}
	running := voiceBridgeStamp{Path: path, Version: "0.5.2-preview.gbbb", Mtime: 2}
	if !current.shouldReplace(running) {
		t.Fatal("removed preview executable should permit replacement")
	}
	running.Version = "0.5.3"
	if current.shouldReplace(running) {
		t.Fatal("removed executable must not permit a version downgrade")
	}
}

func TestVoiceBridgeSideBySideCLIDoesNotDowngradePlugin(t *testing.T) {
	home := setupVoiceDaemonProfile(t)
	cli := copyTestExecutable(t, home, "nearic-cli")
	plugin := copyTestExecutable(t, home, "nearic-plugin")
	older := time.Now().Add(-time.Hour)
	if err := os.Chtimes(cli, older, older); err != nil {
		t.Fatal(err)
	}
	original := BuildVersion()
	defer SetBuildVersion(original)
	const cliVersion = "0.5.2-preview.gaaa"
	const pluginVersion = "runtime-v0.5.2-preview.gbbb"
	t.Setenv("NEARIC_TEST_DAEMON_VERSION", cliVersion)
	pid, done := startFakeVoiceBridge(t, cli)
	if runningVoiceBridgeStamp().Version != cliVersion {
		t.Fatal("missing CLI version in daemon stamp")
	}
	t.Setenv("NEARIC_TEST_DAEMON_VERSION", pluginVersion)
	SetBuildVersion(pluginVersion)
	if err := UpgradeVoiceBridgeIfRunning(plugin); err != nil {
		t.Fatal(err)
	}
	assertReplacedVoiceBridge(t, pid, done, plugin)
	pluginPID := readVoiceBridgePID()
	for _, version := range []string{cliVersion, "0.5.1", "v0.4.10"} {
		SetBuildVersion(version)
		if err := UpgradeVoiceBridgeIfRunning(cli); err != nil {
			t.Fatal(err)
		}
		if err := StartVoiceBridgeBackground(cli); err != nil {
			t.Fatal(err)
		}
		if readVoiceBridgePID() != pluginPID || runningVoiceBridgeStamp().Version != pluginVersion {
			t.Fatalf("CLI %s replaced newer plugin daemon", version)
		}
	}
}

func TestUpgradeVoiceBridgeReplacesLegacyTextStampOnce(t *testing.T) {
	home := setupVoiceDaemonProfile(t)
	exe := copyTestExecutable(t, home, "nearic")
	pid, done := startFakeVoiceBridge(t, exe)
	if err := os.WriteFile(voiceBridgeStampFile(t), []byte(exe+"\t100\t42\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := UpgradeVoiceBridgeIfRunning(exe); err != nil {
		t.Fatal(err)
	}
	assertReplacedVoiceBridge(t, pid, done, exe)
	currentPID := readVoiceBridgePID()
	if err := UpgradeVoiceBridgeIfRunning(exe); err != nil {
		t.Fatal(err)
	}
	if readVoiceBridgePID() != currentPID || runningVoiceBridgeStamp().Version != BuildVersion() {
		t.Fatal("legacy daemon did not acquire a stable versioned stamp")
	}
}

func TestVoiceOutboundAutoStartsDaemon(t *testing.T) {
	for _, command := range []string{"reply", "progress"} {
		t.Run(command, func(t *testing.T) {
			home := setupVoiceDaemonProfile(t)
			t.Setenv("NEARIC_BRIDGE_EXECUTABLE", copyTestExecutable(t, home, "nearic"))
			sid := NewOperationID()
			t.Setenv("NEARIC_TEST_DAEMON_CLI_SESSION", sid)
			send, want := ReplyVoiceTurnCLI, "replied"
			if command == "progress" {
				send, want = ProgressVoiceTurnCLI, "progress_sent"
			}
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			res, err := send(ctx, "", sid, "Проверка")
			if err != nil || res["outcome"] != want || !IsVoiceBridgeDaemonRunning("auto") {
				t.Fatalf("failed to start daemon: %v, %v", res, err)
			}
		})
	}
}
