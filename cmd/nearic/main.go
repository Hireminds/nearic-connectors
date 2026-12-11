package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/Hireminds/nearic-connectors/internal/claude"
	"github.com/Hireminds/nearic-connectors/internal/codex"
	"github.com/Hireminds/nearic-connectors/internal/core"
)

var version = "development"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "nearic:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) >= 1 && args[0] == "voice-bridge" {
		return runVoiceBridge(ctx, args[1:])
	}
	if len(args) >= 1 && args[0] == "voice" {
		return runVoiceSettings(ctx, args[1:])
	}
	if len(args) == 1 {
		switch args[0] {
		case "--version":
			fmt.Println(version)
			return nil
		case "desktop-probe":
			return codex.ServeDesktopProbe(ctx, os.Stdin, os.Stdout, version)
		}
	}
	if len(args) >= 2 {
		switch args[0] {
		case "ping-login":
			if len(args) != 2 {
				return errors.New("usage: nearic ping-login INSTALLATION")
			}
			return codex.PingLogin(ctx, os.Stdout, args[1])
		case "owner-login":
			if len(args) != 2 {
				return errors.New("usage: nearic owner-login INSTALLATION")
			}
			return codex.OwnerLogin(ctx, os.Stdout, args[1])
		case "chat-init", "chat-ping", "mcp-agent", "claude-post-tool":
			return codex.RunAgent(ctx, os.Stdin, os.Stdout, version, args)
		}
		return codex.RunSSH(ctx, os.Stdin, os.Stdout, os.Stderr, version, args)
	}
	return errors.New("usage: nearic --version | voice | voice-bridge | {admission|check|login} INSTALLATION | codex INSTALLATION [resume THREAD] PROMPT")
}

func runVoiceBridge(ctx context.Context, args []string) error {
	adapterName := "codex"
	checkOnly := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--daemon":
		case "--check":
			checkOnly = true
		case "--adapter":
			if i+1 >= len(args) {
				return errors.New("usage: nearic voice-bridge [--adapter codex|claude_code] [--daemon] [--check]")
			}
			i++
			adapterName = args[i]
		default:
			return errors.New("usage: nearic voice-bridge [--adapter codex|claude_code] [--daemon] [--check]")
		}
	}
	origin := os.Getenv("NEARIC_ORIGIN")
	if origin == "" {
		origin = "https://nearic.ru"
	}
	rt, err := core.NewRuntime(origin, nil)
	if err != nil {
		return err
	}
	var adapter core.VoiceRuntimeAdapter
	platform := "codex"
	switch adapterName {
	case "codex":
		adapter = codex.NewVoiceAdapter(func(c context.Context) (codex.AppServerTransport, error) {
			return codex.SpawnAppServerTransport(c, os.Getenv("NEARIC_CODEX_BIN"))
		})
	case "claude", "claude_code":
		platform = "claude"
		adapter = claude.NewVoiceAdapter(func(c context.Context, id string) (claude.StreamProcess, error) {
			return claude.SpawnClaudeStreamProcess(c, os.Getenv("NEARIC_CLAUDE_EXE"), id)
		})
	default:
		return fmt.Errorf("unsupported voice-bridge adapter %q", adapterName)
	}
	_, bindings, err := rt.LoadVoiceBridgeState(ctx, platform)
	if err != nil {
		return err
	}
	if checkOnly {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"outcome":          "ready",
			"adapter":          string(adapter.AdapterKind()),
			"voiceWakeCapable": core.IsSurfaceVoiceWakeCapable(adapter.AdapterKind()),
			"boundSessions":    len(bindings),
		})
	}
	bridge, err := core.NewConnectorVoiceBridge(core.VoiceBridgeOptions{
		Endpoint: rt.VoiceBridgeEndpoint(),
		AuthProvider: func(c context.Context) (core.VoiceBridgeAuth, error) {
			auth, _, err := rt.LoadVoiceBridgeState(c, platform)
			return auth, err
		},
		Adapter:         adapter,
		InitialSessions: bindings,
	})
	if err != nil {
		return err
	}
	return bridge.Run(ctx)
}

func runVoiceSettings(ctx context.Context, args []string) error {
	ctrl := core.VoiceSessionControl{}
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--json":
		case "--progress":
			if i+1 >= len(args) {
				return errors.New("missing value for --progress")
			}
			i++
			ctrl.VoiceProgress = core.VoiceProgressMode(args[i])
		case "--policy":
			if i+1 >= len(args) {
				return errors.New("missing value for --policy")
			}
			i++
			ctrl.MidWorkPolicy = core.MidWorkPolicy(args[i])
		case "--wake-word":
			if i+1 >= len(args) {
				return errors.New("missing value for --wake-word")
			}
			i++
			ctrl.WakeWordID = args[i]
		case "--device":
			if i+1 >= len(args) {
				return errors.New("missing value for --device")
			}
			i++
			ctrl.DeviceID = args[i]
		default:
			return errors.New("usage: nearic voice [--progress off|auto|all] [--policy steer|queue|interrupt] [--wake-word ID] [--device ID] [--json]")
		}
	}
	if err := ctrl.Validate(); err != nil {
		return err
	}
	origin := os.Getenv("NEARIC_ORIGIN")
	if origin == "" {
		origin = "https://nearic.ru"
	}
	rt, err := core.NewRuntime(origin, nil)
	if err != nil {
		return err
	}
	res := rt.Handle(ctx, core.RuntimeRequest{
		Platform:      "portable",
		Profile:       os.Getenv("NEARIC_CONTEXT_PROFILE"),
		Conversation:  os.Getenv("NEARIC_CONTEXT_ID"),
		Action:        "voiceSettings",
		DeviceID:      ctrl.DeviceID,
		VoiceProgress: string(ctrl.VoiceProgress),
		MidWorkPolicy: string(ctrl.MidWorkPolicy),
		WakeWordID:    ctrl.WakeWordID,
	})
	return json.NewEncoder(os.Stdout).Encode(res)
}
