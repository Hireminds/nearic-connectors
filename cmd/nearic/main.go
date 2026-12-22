package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"syscall"

	"github.com/Hireminds/nearic-connectors/internal/claude"
	"github.com/Hireminds/nearic-connectors/internal/codex"
	"github.com/Hireminds/nearic-connectors/internal/core"
)

var version = "development"
var claudeSessionIDPattern = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)

func main() {
	core.SetBuildVersion(version)
	// SIGTERM (StopVoiceBridgeDaemon, launchd, systemd) cancels ctx so the voice bridge clears its
	// PID records and exits with status 0; a repeated signal falls back to the default action.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	if len(os.Args) > 1 && os.Args[1] == "wrap" {
		code, err := core.RunWrapCLI(ctx, os.Args[2:], customServiceClient)
		if err != nil {
			fmt.Fprintln(os.Stderr, "nearic wrap:", err)
		}
		os.Exit(code)
	}
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "nearic:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 1 && (args[0] == "--help" || args[0] == "-h") {
		fmt.Println("nearic --version | voice | voice-bridge | wrap | {admission|check|login} INSTALLATION | codex INSTALLATION [resume THREAD] PROMPT")
		fmt.Println(core.VoiceCLIUsage)
		fmt.Println(core.WrapUsage)
		return nil
	}
	if len(args) >= 1 && args[0] == "voice-bridge" {
		return runVoiceBridge(ctx, args[1:])
	}
	if len(args) >= 1 && args[0] == "voice" {
		if core.IsVoiceCLIAction(args[1:]) {
			status := core.RuntimeRequest{Action: "status"}
			populateHostConversationAddress(&status)
			return core.RunVoiceCLIAction(ctx, args[1:], status, customServiceClient)
		}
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
			err := codex.RunAgent(ctx, os.Stdin, os.Stdout, version, args)
			if err == nil && args[0] == "chat-init" {
				_ = core.StartVoiceBridgeBackground("")
			}
			return err
		}
		return codex.RunSSH(ctx, os.Stdin, os.Stdout, os.Stderr, version, args)
	}
	return errors.New("usage: nearic --version | voice | voice-bridge | wrap | {admission|check|login} INSTALLATION | codex INSTALLATION [resume THREAD] PROMPT")
}

func customServiceClient(caFile string) (*http.Client, error) {
	if caFile == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, errors.New("invalid Nearic CA file")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport}, nil
}

func classifyBridgeLoadOutcome(err error) string {
	switch {
	case errors.Is(err, core.ErrVoiceAuthRevoked):
		return "auth_revoked"
	case errors.Is(err, core.ErrVoiceAuthRequired):
		return "authentication_required"
	default:
		return "temporarily_unavailable"
	}
}

func buildConnectorBridgeAdapter(adapterName string) (core.VoiceRuntimeAdapter, string, func(), error) {
	switch adapterName {
	case "", "auto":
		ca := codex.NewVoiceAdapter(func(c context.Context) (codex.AppServerTransport, error) {
			return codex.SpawnAppServerTransport(c, os.Getenv("NEARIC_CODEX_BIN"))
		})
		cla := claude.NewVoiceAdapterWithDir(func(c context.Context, id, projectDir string) (claude.StreamProcess, error) {
			return claude.SpawnClaudeStreamProcessInDir(c, os.Getenv("NEARIC_CLAUDE_EXE"), id, projectDir)
		})
		cliAdapter, cliErr := core.NewCLIVoiceAdapter()
		adapters := map[string]core.VoiceRuntimeAdapter{
			"codex":  ca,
			"claude": cla,
		}
		closers := []func() error{ca.Close, cla.Close}
		if cliErr == nil && cliAdapter != nil {
			adapters["cli"] = cliAdapter
			closers = append(closers, cliAdapter.Close)
		}
		multi := core.NewMultiVoiceAdapter(adapters, closers...)
		return multi, "auto", func() { _ = multi.Close() }, nil
	case "codex":
		ca := codex.NewVoiceAdapter(func(c context.Context) (codex.AppServerTransport, error) {
			return codex.SpawnAppServerTransport(c, os.Getenv("NEARIC_CODEX_BIN"))
		})
		return ca, "codex", func() { _ = ca.Close() }, nil
	case "claude", "claude_code":
		cla := claude.NewVoiceAdapterWithDir(func(c context.Context, id, projectDir string) (claude.StreamProcess, error) {
			return claude.SpawnClaudeStreamProcessInDir(c, os.Getenv("NEARIC_CLAUDE_EXE"), id, projectDir)
		})
		return cla, "claude", func() { _ = cla.Close() }, nil
	default:
		return nil, "", nil, fmt.Errorf("unsupported voice-bridge adapter %q", adapterName)
	}
}

func runVoiceBridge(ctx context.Context, args []string) error {
	adapterName := "auto"
	checkOnly := false
	ensureOnly := false
	stopOnly := false
	autoExit := false
	jsonOut := false
	const usage = "usage: nearic voice-bridge [--adapter auto|codex|claude_code] [--daemon] [--auto-exit] [--ensure] [--stop] [--check] [--json]"
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--daemon":
		case "--auto-exit":
			autoExit = true
		case "--ensure":
			ensureOnly = true
		case "--stop":
			stopOnly = true
		case "--check":
			checkOnly = true
		case "--json":
			jsonOut = true
		case "--adapter":
			if i+1 >= len(args) {
				return errors.New(usage)
			}
			i++
			adapterName = args[i]
		default:
			return errors.New(usage)
		}
	}
	if stopOnly {
		core.StopVoiceBridgeDaemon()
		return nil
	}
	origin := os.Getenv("NEARIC_ORIGIN")
	if origin == "" {
		origin = "https://nearic.ru"
	}
	client, err := customServiceClient(os.Getenv("NEARIC_CA_FILE"))
	if err != nil {
		return err
	}
	rt, err := core.NewRuntime(origin, client)
	if err != nil {
		return err
	}
	if ensureOnly {
		if core.IsVoiceBridgeDaemonRunning("auto") {
			return nil
		}
		snap, lerr := rt.LoadVoiceBridgeSnapshot(ctx, "auto", false)
		if lerr != nil {
			if errors.Is(lerr, core.ErrVoiceAuthRequired) || errors.Is(lerr, core.ErrVoiceAuthRevoked) {
				core.StopVoiceBridgeDaemon()
			}
			return nil
		}
		if len(snap.Bindings) == 0 && len(snap.UnresolvedRoutes) == 0 && len(core.ScanLocalConversations("auto")) == 0 {
			return nil
		}
		return core.StartVoiceBridgeBackground("")
	}

	adapter, platform, closeAdapter, err := buildConnectorBridgeAdapter(adapterName)
	if err != nil {
		return err
	}
	defer closeAdapter()

	initialSnap, err := rt.LoadVoiceBridgeSnapshot(ctx, platform, false)
	bindings := initialSnap.Bindings
	if err != nil {
		if autoExit && (errors.Is(err, core.ErrVoiceAuthRequired) || errors.Is(err, core.ErrVoiceAuthRevoked)) {
			core.UninstallVoiceBridgeAutostart()
			return nil
		}
		if jsonOut {
			return json.NewEncoder(os.Stdout).Encode(map[string]any{
				"outcome":          classifyBridgeLoadOutcome(err),
				"adapter":          string(adapter.AdapterKind()),
				"voiceWakeCapable": false,
			})
		}
		return err
	}
	if checkOnly {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{
			"outcome":          "ready",
			"adapter":          string(adapter.AdapterKind()),
			"voiceWakeCapable": core.IsSurfaceVoiceWakeCapable(adapter.AdapterKind()),
			"boundSessions":    len(bindings),
			"daemonRunning":    core.IsVoiceBridgeDaemonRunning(platform),
		})
	}

	lockFile, err := core.AcquireVoiceBridgeLock(platform)
	if err != nil {
		if autoExit {
			return nil
		}
		return err
	}
	defer lockFile.Close()
	core.WriteVoiceBridgePID()
	defer core.ClearVoiceBridgePID()

	endpoint := os.Getenv("NEARIC_VOICE_WS_URL")
	if endpoint == "" {
		endpoint = rt.VoiceBridgeEndpoint()
	}
	var bridge *core.ConnectorVoiceBridge
	bridge, err = core.NewConnectorVoiceBridge(core.VoiceBridgeOptions{
		Endpoint:  endpoint,
		TLSConfig: rt.VoiceBridgeTLSConfig(),
		AuthProvider: func(c context.Context) (core.VoiceBridgeAuth, error) {
			snap, lerr := rt.LoadVoiceBridgeSnapshot(c, platform, false)
			if lerr == nil && bridge != nil {
				_ = bridge.MergeBindingsSnapshot(snap.Bindings, snap.UnresolvedRoutes)
			}
			return snap.Auth, lerr
		},
		RefreshAuthProvider: func(c context.Context) (core.VoiceBridgeAuth, error) {
			snap, lerr := rt.LoadVoiceBridgeSnapshot(c, platform, true)
			if lerr == nil && bridge != nil {
				_ = bridge.MergeBindingsSnapshot(snap.Bindings, snap.UnresolvedRoutes)
			}
			return snap.Auth, lerr
		},
		ReloadLocalSnapshot: func(c context.Context) (core.VoiceBridgeStateSnapshot, error) {
			return rt.LoadVoiceBridgeSnapshot(c, platform, false)
		},
		DiscoverAccountSessions: func(accountSessions []core.AccountSessionHint) []core.BridgeSessionBinding {
			return core.MatchAccountSessionsToLocal(platform, accountSessions, core.ScanLocalConversations(platform))
		},
		DiscoverArchivedSessions: func(accountSessions []core.AccountSessionHint) []core.BridgeSessionBinding {
			return core.MatchAccountSessionsToLocal(platform, accountSessions, core.ScanArchivedConversations(platform))
		},
		CheckLocalArchived: func() map[string]bool {
			return core.ArchivedConversationSet(platform)
		},
		Adapter:                 adapter,
		InitialSessions:         bindings,
		InitialUnresolvedRoutes: initialSnap.UnresolvedRoutes,
		ExitWhenZeroSessions:    autoExit,
		OnZeroSessions: func() {
			core.UninstallVoiceBridgeAutostart()
			core.ClearVoiceBridgePID()
		},
	})
	if err != nil {
		return err
	}
	runErr := bridge.Run(ctx)
	if autoExit && errors.Is(runErr, core.ErrVoiceAuthRevoked) {
		return nil
	}
	if ctx.Err() != nil && errors.Is(runErr, ctx.Err()) {
		return nil
	}
	return runErr
}

func populateHostConversationAddress(q *core.RuntimeRequest) {
	hasEnv := func(names ...string) bool {
		for _, n := range names {
			if _, ok := os.LookupEnv(n); ok {
				return true
			}
		}
		return false
	}
	claudeEnv := hasEnv("CLAUDE_CODE_SESSION_ID", "CLAUDECODE", "NEARIC_CLAUDE_BIN")
	thread := os.Getenv("CODEX_THREAD_ID")
	codexEnv := hasEnv("CODEX_THREAD_ID", "CODEX_SANDBOX", "CODEX_CI", "CODEX_TOOL_CALL_ID")
	portableEnv := hasEnv("NEARIC_CONTEXT_PROFILE", "NEARIC_CONTEXT_ID")

	switch {
	case os.Getenv("NEARIC_WRAPPED") == "1" && os.Getenv("NEARIC_CONTEXT_PROFILE") != "" && os.Getenv("NEARIC_CONTEXT_ID") != "":
		q.Platform, q.Profile, q.Conversation = "portable", os.Getenv("NEARIC_CONTEXT_PROFILE"), os.Getenv("NEARIC_CONTEXT_ID")
	case (claudeEnv && codexEnv) || (portableEnv && (claudeEnv || codexEnv)):
		q.Platform = "conflict"
	case claudeEnv:
		q.Platform = "claude"
		session := os.Getenv("CLAUDE_CODE_SESSION_ID")
		if claudeSessionIDPattern.MatchString(session) {
			profile := os.Getenv("CLAUDE_CONFIG_DIR")
			if profile == "" {
				if home, err := os.UserHomeDir(); err == nil {
					profile = filepath.Join(home, ".claude")
				}
			}
			if filepath.IsAbs(profile) {
				if canonical, err := filepath.EvalSymlinks(profile); err == nil {
					if info, err := os.Stat(canonical); err == nil && info.IsDir() {
						q.Profile = canonical
						q.Conversation = session
					}
				}
			}
		}
	case codexEnv:
		q.Platform = "codex"
		if profile, err := codex.RuntimeProfile(); err == nil && thread != "" {
			q.Profile = profile
			q.Conversation = thread
		}
	case portableEnv:
		q.Platform = "portable"
		q.Profile = os.Getenv("NEARIC_CONTEXT_PROFILE")
		q.Conversation = os.Getenv("NEARIC_CONTEXT_ID")
	case os.Getenv("NEARIC_SHELL_ID") != "":
		q.Platform = "terminal"
		q.Profile = "shell"
		q.Conversation = os.Getenv("NEARIC_SHELL_ID")
		q.ShellPID, _ = strconv.Atoi(os.Getenv("NEARIC_SHELL_PID"))
	}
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
	client, err := customServiceClient(os.Getenv("NEARIC_CA_FILE"))
	if err != nil {
		return err
	}
	rt, err := core.NewRuntime(origin, client)
	if err != nil {
		return err
	}
	req := core.RuntimeRequest{
		Action:        "voiceSettings",
		DeviceID:      ctrl.DeviceID,
		VoiceProgress: string(ctrl.VoiceProgress),
		MidWorkPolicy: string(ctrl.MidWorkPolicy),
		WakeWordID:    ctrl.WakeWordID,
	}
	populateHostConversationAddress(&req)
	res := rt.Handle(ctx, req)
	return json.NewEncoder(os.Stdout).Encode(res)
}
