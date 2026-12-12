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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	lock, err := AcquireVoiceBridgeLock("auto")
	if err != nil {
		return 0 // --auto-exit: another daemon already owns the profile.
	}
	defer lock.Close()
	WriteVoiceBridgePID()
	defer ClearVoiceBridgePID()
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
