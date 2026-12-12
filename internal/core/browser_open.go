package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

var browserOpenSeen sync.Map

// tryAutoOpenVerificationURI opens the Nearic device verification page in the local desktop browser
// at most once per userCode when running on an interactive local desktop (not CI, not SSH, not headless).
func tryAutoOpenVerificationURI(verificationURI, userCode string) {
	link := strings.TrimSpace(verificationURI)
	code := strings.TrimSpace(userCode)
	if link == "" || code == "" {
		return
	}
	override := strings.TrimSpace(os.Getenv("NEARIC_BROWSER_OPEN_CMD"))
	if !strings.HasPrefix(link, "https://") && (override == "" || !strings.HasPrefix(link, "http://127.0.0.1:")) {
		return
	}
	if os.Getenv("CI") != "" || os.Getenv("NEARIC_NO_BROWSER") != "" ||
		os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		return
	}
	if override == "" && strings.HasSuffix(os.Args[0], ".test") {
		return
	}

	var opener string
	switch {
	case override != "":
		opener = override
	case runtime.GOOS == "darwin":
		opener = "open"
	case runtime.GOOS == "linux" && (os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""):
		opener = "xdg-open"
	default:
		return
	}

	if _, loaded := browserOpenSeen.LoadOrStore(code, true); loaded {
		return
	}
	if dir, err := privateRouteDirectory(); err == nil {
		marker := filepath.Join(dir, "last-browser-code")
		if prev, rerr := os.ReadFile(marker); rerr == nil && strings.TrimSpace(string(prev)) == code {
			return
		}
		_ = os.WriteFile(marker, []byte(code+"\n"), 0600)
	}

	devNull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	cmd := exec.Command(opener, link)
	cmd.Stdin = devNull
	cmd.Stdout = devNull
	cmd.Stderr = devNull
	if err := cmd.Start(); err != nil {
		_ = devNull.Close()
		return
	}
	_ = devNull.Close()
	go func() {
		_ = cmd.Wait()
	}()
}
