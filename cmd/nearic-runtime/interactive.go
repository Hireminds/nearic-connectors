package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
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

func showLogin(w io.Writer, r core.RuntimeResult) {
	fmt.Fprintf(w, "Откройте %s\nКод %s\nУстановка %s\nОтпечаток %s\nСверьте данные и подтвердите вход в браузере.\n", r["verificationUri"], r["userCode"], r["installationId"], r["fingerprint"])
}

func interact(ctx context.Context, q core.RuntimeRequest, handle func(context.Context, core.RuntimeRequest) core.RuntimeResult, input io.Reader, out io.Writer) (core.RuntimeResult, error) {
	lines := bufio.NewScanner(input)
	shown := false
	for {
		r := handle(ctx, q)
		if r["questionId"] != nil {
			return r, nil
		}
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
			q.Title = ""
			q.Action, q.Session, q.Transfer, q.DeviceID = "continue", "", "", ""
			delay = time.Duration(r["retryAfterMs"].(uint64)) * time.Millisecond
		case "transfer_required":
			token, _ := r["transfer"].(string)
			name, _ := r["session"].(string)
			device, _ := r["deviceId"].(string)
			label, _ := r["deviceName"].(string)
			if token == "" || name == "" || device == "" || label == "" || r["effect"] != "move_session" {
				return r, nil
			}
			fmt.Fprintf(out, "Сессия %q, BOX %q (%s). Прежний разговор отключится. Здесь сессия заменит текущий выбор. Перенести? [да/Нет] ", name, label, device)
			answer, err := readAnswer(ctx, lines)
			if err != nil {
				return nil, err
			}
			if !yes(answer) {
				if q.RequestID != "" {
					cancel := q
					cancel.Title = ""
					cancel.Action, cancel.Session, cancel.Transfer, cancel.DeviceID = "cancel", "", "", ""
					if stopped := handle(ctx, cancel); stopped["outcome"] != "cancelled" {
						return stopped, nil
					}
				}
				q.Title = ""
				q.Action, q.Session, q.Transfer, q.DeviceID, q.RequestID = "status", "", "", "", ""
				current := handle(ctx, q)
				declined := core.RuntimeResult{"outcome": "transfer_declined"}
				if current["outcome"] == "status" && current["session"] != nil {
					declined["session"] = current["session"]
				}
				return declined, nil
			}
			// The challenge completes the original operation. Approval starts a new one.
			q.Action, q.Session, q.Transfer, q.RequestID, q.DeviceID = "connect", name, token, "", device
			continue
		case "selection_required":
			q.Title = ""
			devices, ok := r["devices"].([]core.ChannelDevice)
			if !ok || len(devices) == 0 || q.RequestID == "" {
				return r, nil
			}
			q.Action, q.Session, q.Transfer = "continue", "", ""
			for i, d := range devices {
				fmt.Fprintf(out, "%d. %q (%s)\n", i+1, d.Name, d.ID)
			}
			for {
				fmt.Fprintf(out, "Выберите BOX [1–%d, Enter для отмены] ", len(devices))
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
