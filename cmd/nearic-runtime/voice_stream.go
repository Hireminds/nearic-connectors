package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/Hireminds/nearic-connectors/internal/core"
)

const (
	voiceListenUsage = "usage: nearic voice listen [--session ID] [--json]"
	wrapUsage        = "usage: nearic wrap [--session NAME_OR_ID] [--] COMMAND [ARGS...]"
)

func localRuntime() (*core.Runtime, error) {
	origin := os.Getenv("NEARIC_ORIGIN")
	if origin == "" {
		origin = "https://nearic.ru"
	}
	client, err := serviceClient(os.Getenv("NEARIC_CA_FILE"))
	if err != nil {
		return nil, err
	}
	return core.NewRuntime(origin, client)
}

// boundSessionID returns the Nearic session of the current conversation context, or "".
func boundSessionID(ctx context.Context) string {
	statusReq, err := commandRequest([]string{"status"})
	if err != nil || statusReq.Platform == "" || statusReq.Platform == "conflict" {
		return ""
	}
	rt, err := localRuntime()
	if err != nil {
		return ""
	}
	sid, _ := rt.Handle(ctx, statusReq)["sessionId"].(string)
	return strings.TrimSpace(sid)
}

// runVoiceListenCLI prints every spoken turn of the session until SIGINT/SIGTERM, one line each.
func runVoiceListenCLI(ctx context.Context, args []string) error {
	var sessionID string
	jsonOut := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
			jsonOut = true
		case "--session":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return fmt.Errorf("missing value for --session")
			}
			i++
			sessionID = strings.TrimSpace(args[i])
		default:
			return fmt.Errorf(voiceListenUsage)
		}
	}
	if sessionID == "" {
		sessionID = boundSessionID(ctx)
	}
	enc := json.NewEncoder(os.Stdout)
	return core.ListenVoiceTurnsCLI(ctx, sessionID, func(turn core.CLIVoiceTurn) error {
		if jsonOut {
			return enc.Encode(turn) // os.Stdout is unbuffered: each line is flushed at once.
		}
		_, err := fmt.Printf("[%s] %s\n", turn.TurnID, turn.Transcript)
		return err
	})
}

func parseWrapArgs(args []string) (session string, command []string, err error) {
	for i := 0; i < len(args); i++ {
		switch {
		case args[i] == "--":
			command = args[i+1:]
		case args[i] == "--session":
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return "", nil, fmt.Errorf("missing value for --session")
			}
			i++
			session = strings.TrimSpace(args[i])
			continue
		case strings.HasPrefix(args[i], "-"):
			return "", nil, fmt.Errorf(wrapUsage)
		default:
			command = args[i:]
		}
		break
	}
	if len(command) == 0 {
		return "", nil, fmt.Errorf(wrapUsage)
	}
	return session, command, nil
}

// runWrapCLI runs a command on a pseudo-terminal with Nearic voice input and exits with its status.
func runWrapCLI(ctx context.Context, args []string) error {
	session, command, err := parseWrapArgs(args)
	if err != nil {
		return err
	}
	env, profile, contextID := core.WrapChildEnv(os.Environ())
	opts := core.WrapOptions{Command: command, Env: env, ForwardSignals: true}
	if core.IsSessionID(session) {
		opts.SessionID = session
	} else {
		rt, err := localRuntime()
		if err != nil {
			return err
		}
		opts.ResolveSession = core.NewWrapSessionResolver(profile, contextID, session, rt.Handle)
	}
	// Signals belong to the wrapped command; RunWrap relays them and returns when it exits.
	code, err := core.RunWrap(context.WithoutCancel(ctx), opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "nearic wrap:", err)
	}
	os.Exit(code)
	return nil
}
