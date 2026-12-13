package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const VoiceCLIUsage = "usage: nearic voice listen [--session ID] [--json] | nearic voice wait [--session ID] [--timeout SEC] [--json] | nearic voice {reply|progress} [--turn ID] [--session ID] [--stdin | TEXT...] [--json]"

type voiceCLIAction struct {
	name, turnID, sessionID, text string
	timeout                       time.Duration
	jsonOut                       bool
}

// IsVoiceCLIAction distinguishes local IPC commands from voice settings.
func IsVoiceCLIAction(args []string) bool {
	return len(args) > 0 && (args[0] == "listen" || args[0] == "wait" || args[0] == "reply" || args[0] == "progress")
}

func parseVoiceCLIAction(args []string, stdin io.Reader) (voiceCLIAction, error) {
	var action voiceCLIAction
	usage := errors.New(VoiceCLIUsage)
	if !IsVoiceCLIAction(args) {
		return action, usage
	}
	action.name = args[0]
	receive := action.name == "wait" || action.name == "listen"
	var parts []string
	var readStdin bool
	for i := 1; i < len(args); i++ {
		switch flag := args[i]; flag {
		case "--json":
			action.jsonOut = true
		case "--session", "--turn", "--timeout":
			i++
			if i >= len(args) || strings.TrimSpace(args[i]) == "" || strings.HasPrefix(args[i], "--") {
				return action, fmt.Errorf("missing value for %s", flag)
			}
			value := strings.TrimSpace(args[i])
			switch flag {
			case "--session":
				action.sessionID = value
			case "--turn":
				if receive {
					return action, usage
				}
				action.turnID = value
			case "--timeout":
				if action.name != "wait" {
					return action, usage
				}
				sec, err := strconv.ParseInt(strings.TrimSuffix(value, "s"), 10, 64)
				if err != nil || sec < 0 || sec > math.MaxInt64/int64(time.Second) {
					return action, errors.New("invalid --timeout (expected non-negative seconds)")
				}
				action.timeout = time.Duration(sec) * time.Second
			}
		case "--stdin":
			readStdin = true
		case "--":
			parts = append(parts, args[i+1:]...)
			i = len(args)
		default:
			if strings.HasPrefix(flag, "--") {
				return action, usage
			}
			parts = append(parts, flag)
		}
	}
	if receive {
		if readStdin || len(parts) > 0 {
			return action, usage
		}
		return action, nil
	}
	action.text = strings.TrimSpace(strings.Join(parts, " "))
	if readStdin && len(parts) > 0 {
		return action, usage
	}
	if readStdin || action.text == "-" {
		raw, err := io.ReadAll(io.LimitReader(stdin, 512*1024))
		if err != nil {
			return action, err
		}
		action.text = strings.TrimSpace(string(raw))
	}
	if action.text == "" {
		return action, usage
	}
	return action, nil
}

// Never turn a failed status lookup into a wildcard listener for other conversations.
func currentVoiceSession(ctx context.Context, status RuntimeRequest, serviceClient func(string) (*http.Client, error)) (string, error) {
	if status.Platform == "" || status.Platform == "conflict" {
		return "", errors.New("context_unverified: specify --session ID or use a connected conversation")
	}
	pinned := ""
	if status.Platform == "portable" && os.Getenv("NEARIC_WRAPPED") == "1" {
		pinned = strings.TrimSpace(os.Getenv("NEARIC_WRAPPED_SESSION"))
		if IsSessionID(pinned) {
			return pinned, nil
		}
	}
	rt, err := voiceCLIRuntime(serviceClient)
	if err != nil {
		return "", err
	}
	if pinned != "" {
		id, ok := NewWrapSessionResolver(status.Profile, status.Conversation, pinned, rt.Handle)(ctx)
		if !ok || id == "" {
			return "", errors.New("wrapped voice session not found")
		}
		return id, nil
	}
	res := rt.Handle(ctx, status)
	if res["outcome"] != "status" {
		return "", fmt.Errorf("voice session lookup failed (%v)", res["outcome"])
	}
	sid, _ := res["sessionId"].(string)
	if strings.TrimSpace(sid) == "" {
		return "", errors.New("no bound voice session (run nearic connect first)")
	}
	return strings.TrimSpace(sid), nil
}

func voiceCLIRuntime(serviceClient func(string) (*http.Client, error)) (*Runtime, error) {
	origin := os.Getenv("NEARIC_ORIGIN")
	if origin == "" {
		origin = "https://nearic.ru"
	}
	client, err := serviceClient(os.Getenv("NEARIC_CA_FILE"))
	if err != nil {
		return nil, err
	}
	return NewRuntime(origin, client)
}

// RunVoiceCLIAction shares IPC syntax and conversation resolution across the two CLI entry points.
func RunVoiceCLIAction(ctx context.Context, args []string, status RuntimeRequest, serviceClient func(string) (*http.Client, error)) error {
	action, err := parseVoiceCLIAction(args, os.Stdin)
	if err != nil {
		return err
	}
	if action.turnID == "" && action.sessionID == "" {
		action.sessionID, err = currentVoiceSession(ctx, status, serviceClient)
		if err != nil {
			return err
		}
	}
	if action.name == "listen" {
		enc := json.NewEncoder(os.Stdout)
		return ListenVoiceTurnsCLI(ctx, action.sessionID, func(turn CLIVoiceTurn) error { return enc.Encode(turn) })
	}
	if action.name == "wait" {
		turn, err := WaitVoiceTurnCLI(ctx, action.sessionID, action.timeout)
		if err != nil {
			return err
		}
		if action.jsonOut {
			return json.NewEncoder(os.Stdout).Encode(turn)
		}
		switch turn.Outcome {
		case "timeout":
			fmt.Println("Таймаут ожидания голосовой реплики с BOX.")
		case "session_disconnected":
			return errors.New("голосовая сессия отключена")
		case "bridge_stopped":
			return errors.New("голосовой мост остановлен")
		default:
			fmt.Printf("[%s] %s\n", turn.TurnID, turn.Transcript)
		}
		return nil
	}

	send := ReplyVoiceTurnCLI
	if action.name == "progress" {
		send = ProgressVoiceTurnCLI
	}
	res, err := send(ctx, action.turnID, action.sessionID, action.text)
	if action.jsonOut && res != nil {
		return json.NewEncoder(os.Stdout).Encode(res)
	}
	if err != nil {
		return err
	}
	if action.name == "progress" {
		fmt.Println("Статус отправлен на Nearic BOX.")
	} else {
		fmt.Println("Ответ отправлен на Nearic BOX.")
	}
	return nil
}
