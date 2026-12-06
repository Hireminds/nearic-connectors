package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/core"
	"golang.org/x/sys/unix"
)

func tty(f *os.File) bool {
	_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	return err == nil
}

// The core validates the URL against the configured HTTPS origin. Always
// print the link, including when the desktop opener cannot be started.
func browserCommand() string {
	if os.Getenv("SSH_CONNECTION") != "" || os.Getenv("SSH_CLIENT") != "" || os.Getenv("SSH_TTY") != "" {
		return ""
	}
	if runtime.GOOS == "darwin" {
		return "/usr/bin/open"
	}
	if os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != "" {
		return "xdg-open"
	}
	return ""
}

func showLogin(w io.Writer, r core.RuntimeResult) {
	fmt.Fprintf(w, "Open %s\nCode %s\nInstallation %s\nFingerprint %s\n", r["verificationUri"], r["userCode"], r["installationId"], r["fingerprint"])
	if cmd := browserCommand(); cmd != "" && w == os.Stdout && tty(os.Stdout) && tty(os.Stdin) {
		if link, ok := r["verificationUri"].(string); ok {
			opener := exec.Command(cmd, link)
			if opener.Start() == nil {
				go opener.Wait()
			}
		}
	}
}

func interact(ctx context.Context, q core.RuntimeRequest, handle func(context.Context, core.RuntimeRequest) core.RuntimeResult, input io.Reader, out io.Writer) (core.RuntimeResult, error) {
	lines := bufio.NewScanner(input)
	shown := false
	for {
		r := handle(ctx, q)
		if id, ok := r["requestId"].(string); ok {
			q.RequestID = id
		}
		var delay time.Duration
		switch r["outcome"] {
		case "authorization_pending":
			if !shown {
				showLogin(out, r)
				shown = true
			}
			delay = time.Duration(r["retryAfterMs"].(int64)) * time.Millisecond
		case "pending":
			delay = time.Duration(r["retryAfterMs"].(uint64)) * time.Millisecond
		case "transfer_required":
			token, _ := r["transfer"].(string)
			name, _ := r["session"].(string)
			if token == "" || name == "" {
				return r, nil
			}
			fmt.Fprintf(out, "Move session %q from its current context? [y/N] ", name)
			answer, err := readAnswer(ctx, lines)
			if err != nil {
				return nil, err
			}
			if !yes(answer) {
				q.Action, q.Session, q.Transfer, q.DeviceID, q.RequestID = "status", "", "", "", ""
				current := handle(ctx, q)
				declined := core.RuntimeResult{"outcome": "transfer_declined"}
				if current["outcome"] == "status" && current["session"] != nil {
					declined["session"] = current["session"]
				}
				return declined, nil
			}
			// The challenge completes the original operation. Approval starts a new one.
			q.Action, q.Session, q.Transfer, q.RequestID = "connect", name, token, ""
			continue
		case "selection_required":
			devices, ok := r["devices"].([]core.ChannelDevice)
			if !ok || len(devices) == 0 || q.RequestID == "" {
				return r, nil
			}
			for i, d := range devices {
				fmt.Fprintf(out, "%d. %q (%s)\n", i+1, d.Name, d.ID)
			}
			for {
				fmt.Fprintf(out, "Choose BOX [1-%d, Enter to cancel]: ", len(devices))
				answer, err := readAnswer(ctx, lines)
				if err != nil {
					return nil, err
				}
				if answer == "" {
					q.Action, q.Session, q.Transfer, q.DeviceID = "cancel", "", "", ""
					return handle(ctx, q), nil
				}
				n, err := strconv.Atoi(answer)
				if err == nil && n >= 1 && n <= len(devices) {
					q.DeviceID = devices[n-1].ID
					break
				}
			}
			continue
		default:
			return r, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

// SIGINT cancels the CLI context even while the terminal is waiting for input.
func readAnswer(ctx context.Context, lines *bufio.Scanner) (string, error) {
	done := make(chan struct{})
	var answer string
	go func() {
		defer close(done)
		if lines.Scan() {
			answer = strings.TrimSpace(lines.Text())
		}
	}()
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-done:
		return answer, lines.Err()
	}
}

func yes(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes", "д", "да":
		return true
	}
	return false
}
