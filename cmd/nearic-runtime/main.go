package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/claude"
	"github.com/Hireminds/nearic-connectors/internal/codex"
	"github.com/Hireminds/nearic-connectors/internal/core"
	"github.com/Hireminds/nearic-connectors/internal/guidance"
)

var version = "dev"

func main() {
	// SIGTERM (StopVoiceBridgeDaemon, launchd, systemd) cancels ctx so the voice bridge clears its
	// PID records and exits with status 0; a repeated signal falls back to the default action.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)
	if err := run(ctx, os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 || args[0] == "--help" || args[0] == "-h" {
		fmt.Println(help)
		return nil
	}
	if args[0] == "operator" {
		return operator(args[1:])
	}
	if args[0] == "doctor" {
		if len(args) > 2 || len(args) == 2 && args[1] != "--repair-permissions" {
			return fmt.Errorf("nearic doctor [--repair-permissions]")
		}
		message, err := core.CheckProfileDirectory(len(args) == 2)
		if err == nil {
			fmt.Println(message)
			if len(args) == 2 {
				// install.sh repairs permissions after every CLI install or update.
				_ = core.UpgradeVoiceBridgeIfRunning("")
			}
		}
		return err
	}
	if args[0] == "--version" {
		fmt.Println(version)
		return nil
	}
	if args[0] == "shell-init" && len(args) == 1 {
		// Opening a shell must not open SQLite or create persistent state.
		fmt.Println(core.NewOperationID())
		return nil
	}
	if args[0] == "voice-bridge" {
		return runVoiceBridgeCLI(ctx, args[1:])
	}
	if args[0] == "voice" && len(args) >= 2 && (args[1] == "wait" || args[1] == "reply") {
		return runVoiceCLIAction(ctx, args[1:])
	}
	single := len(args)%2 == 0 && args[len(args)-1] == "--json"
	if single {
		args = args[:len(args)-1]
	}
	origin := os.Getenv("NEARIC_ORIGIN")
	if origin == "" {
		origin = "https://nearic.ru"
	}
	client, err := serviceClient(os.Getenv("NEARIC_CA_FILE"))
	if err != nil {
		return err
	}
	runtime, err := core.NewRuntime(origin, client)
	if err != nil {
		return err
	}
	var q core.RuntimeRequest
	switch args[0] {
	case "login":
		if len(args) != 1 {
			return fmt.Errorf("usage: nearic login")
		}
		if single {
			return json.NewEncoder(os.Stdout).Encode(runtime.Login(ctx))
		}
		return login(ctx, runtime)
	case "mcp":
		if len(args) != 1 {
			return fmt.Errorf("usage: nearic mcp")
		}
		handleWithBridge := func(c context.Context, req core.RuntimeRequest) core.RuntimeResult {
			res := runtime.Handle(c, req)
			syncDaemonForOutcome(req, res)
			return res
		}
		// A client plugin update restarts the MCP server from the new binary; replace a stale
		// running voice bridge before serving. This writes nothing to the JSON-RPC stdio.
		_ = core.UpgradeVoiceBridgeIfRunning("")
		// Claude Code sessions also receive voice turns as notifications/claude/channel.
		return codex.ServeRuntimeWithChannel(ctx, os.Stdin, os.Stdout, version, handleWithBridge, claude.NewChannelServer())
	case "bridge":
		decoder := json.NewDecoder(io.LimitReader(os.Stdin, 65536))
		decoder.DisallowUnknownFields()
		if len(args) != 1 || decoder.Decode(&q) != nil || decoder.Decode(new(any)) != io.EOF {
			return fmt.Errorf("invalid adapter request")
		}
		if q.Platform != "openclaw" {
			return json.NewEncoder(os.Stdout).Encode(core.RuntimeResult{"outcome": "context_unverified"})
		}
	default:
		q, err = commandRequest(args)
		if err != nil {
			return err
		}
		var result core.RuntimeResult
		if !single && q.Platform == "terminal" && tty(os.Stdin) && tty(os.Stdout) && tty(os.Stderr) {
			result, err = interact(ctx, q, runtime.Handle, os.Stdin, os.Stderr)
			if err != nil {
				return err
			}
		} else {
			result = runtime.Handle(ctx, q)
		}
		syncDaemonForOutcome(q, result)
		if result["outcome"] == "context_unverified" {
			result["message"] = "Check the current client conversation. In a terminal, source the Nearic installer or open an initialized interactive Bash or Zsh. For another agent, provide stable NEARIC_CONTEXT_PROFILE and per-conversation NEARIC_CONTEXT_ID on every call."
		}
		result = guidance.CLI(q, result)
		if single {
			return json.NewEncoder(os.Stdout).Encode(result)
		}
		return display(result)
	}
	return json.NewEncoder(os.Stdout).Encode(guidance.Native(q, runtime.Handle(ctx, q)))
}

func login(ctx context.Context, r *core.Runtime) error {
	shown := false
	for {
		result := r.Login(ctx)
		switch result["outcome"] {
		case "authorized":
			fmt.Println("Вход в Nearic выполнен. Для подключения BOX выполните nearic connect.")
			return nil
		case "authorization_pending":
			if !shown {
				showLogin(os.Stdout, result)
				shown = true
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(time.Duration(result["retryAfterMs"].(int64)) * time.Millisecond):
			}
		case "check_owner_access":
			return fmt.Errorf("%s", result["message"])
		default:
			return display(result)
		}
	}
}

func serviceClient(path string) (*http.Client, error) {
	if path == "" {
		return nil, nil
	}
	pem, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("invalid Nearic CA file")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	return &http.Client{Transport: transport}, nil
}

func syncDaemonForOutcome(q core.RuntimeRequest, result core.RuntimeResult) {
	switch result["outcome"] {
	case "connected":
		if q.Platform == "codex" || q.Platform == "claude" || q.Platform == "portable" || q.Platform == "terminal" {
			_ = core.StartVoiceBridgeBackground("")
		}
	case "status", "voice_settings":
		if sid, _ := result["sessionId"].(string); strings.TrimSpace(sid) != "" {
			if q.Platform == "codex" || q.Platform == "claude" || q.Platform == "portable" || q.Platform == "terminal" {
				_ = core.StartVoiceBridgeBackground("")
			}
		}
	case "logged_out", "signed_out", "access_revoked":
		core.StopVoiceBridgeDaemon()
	}
}

func buildBridgeAdapter(adapterName string) (core.VoiceRuntimeAdapter, string, func(), error) {
	switch adapterName {
	case "", "auto":
		ca := codex.NewVoiceAdapter(func(c context.Context) (codex.AppServerTransport, error) {
			return codex.SpawnAppServerTransport(c, os.Getenv("NEARIC_CODEX_BIN"))
		})
		cla := claude.NewVoiceAdapterWithDir(func(c context.Context, convID, projectDir string) (claude.StreamProcess, error) {
			return claude.SpawnClaudeStreamProcessInDir(c, os.Getenv("NEARIC_CLAUDE_EXE"), convID, projectDir)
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
		cla := claude.NewVoiceAdapterWithDir(func(c context.Context, convID, projectDir string) (claude.StreamProcess, error) {
			return claude.SpawnClaudeStreamProcessInDir(c, os.Getenv("NEARIC_CLAUDE_EXE"), convID, projectDir)
		})
		return cla, "claude", func() { _ = cla.Close() }, nil
	default:
		return nil, "", nil, fmt.Errorf("unsupported voice-bridge adapter %q", adapterName)
	}
}

func runVoiceBridgeCLI(ctx context.Context, args []string) error {
	adapterName := "auto"
	checkOnly := false
	ensureOnly := false
	stopOnly := false
	autoExit := false
	jsonOut := false
	wsHeadersOnly := false
	forceRefresh := false
	const usage = "usage: nearic voice-bridge [--adapter auto|codex|claude_code] [--daemon] [--auto-exit] [--ensure] [--stop] [--check] [--ws-headers] [--force-refresh] [--json]"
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
		case "--ws-headers":
			wsHeadersOnly = true
		case "--force-refresh":
			forceRefresh = true
		case "--json":
			jsonOut = true
		case "--adapter":
			if i+1 >= len(args) {
				return fmt.Errorf(usage)
			}
			i++
			adapterName = args[i]
		default:
			return fmt.Errorf(usage)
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
	client, err := serviceClient(os.Getenv("NEARIC_CA_FILE"))
	if err != nil {
		return err
	}
	runtime, err := core.NewRuntime(origin, client)
	if err != nil {
		return err
	}

	if wsHeadersOnly {
		endpoint := os.Getenv("NEARIC_VOICE_WS_URL")
		if endpoint == "" {
			endpoint = runtime.VoiceBridgeEndpoint()
		}
		hdrs, herr := runtime.BuildSignedVoiceWSHeaders(ctx, endpoint, forceRefresh)
		if herr != nil {
			outcomeName := "temporarily_unavailable"
			if errors.Is(herr, core.ErrVoiceAuthRevoked) {
				outcomeName = "auth_revoked"
			} else if errors.Is(herr, core.ErrVoiceAuthRequired) {
				outcomeName = "authentication_required"
			}
			return json.NewEncoder(os.Stdout).Encode(core.RuntimeResult{
				"outcome": outcomeName,
			})
		}
		return json.NewEncoder(os.Stdout).Encode(core.RuntimeResult{
			"outcome": "ok",
			"wsUrl":   endpoint,
			"headers": hdrs,
		})
	}

	if ensureOnly {
		if core.IsVoiceBridgeDaemonRunning("auto") {
			return nil
		}
		_, bindings, lerr := runtime.LoadVoiceBridgeState(ctx, "auto")
		if lerr != nil {
			if errors.Is(lerr, core.ErrVoiceAuthRequired) || errors.Is(lerr, core.ErrVoiceAuthRevoked) {
				core.StopVoiceBridgeDaemon()
			}
			return nil
		}
		if len(bindings) == 0 && len(core.ScanLocalConversations("auto")) == 0 {
			return nil
		}
		return core.StartVoiceBridgeBackground("")
	}

	adapter, platformFilter, closeAdapter, err := buildBridgeAdapter(adapterName)
	if err != nil {
		return err
	}
	defer closeAdapter()

	_, bindings, err := runtime.LoadVoiceBridgeState(ctx, platformFilter)
	if err != nil {
		if autoExit && (errors.Is(err, core.ErrVoiceAuthRequired) || errors.Is(err, core.ErrVoiceAuthRevoked)) {
			core.UninstallVoiceBridgeAutostart()
			return nil
		}
		if jsonOut {
			outcomeName := "temporarily_unavailable"
			if errors.Is(err, core.ErrVoiceAuthRevoked) {
				outcomeName = "auth_revoked"
			} else if errors.Is(err, core.ErrVoiceAuthRequired) {
				outcomeName = "authentication_required"
			}
			return json.NewEncoder(os.Stdout).Encode(core.RuntimeResult{
				"outcome":          outcomeName,
				"adapter":          string(adapter.AdapterKind()),
				"voiceWakeCapable": false,
			})
		}
		return err
	}
	if checkOnly {
		out := core.RuntimeResult{
			"outcome":          "ready",
			"adapter":          string(adapter.AdapterKind()),
			"voiceWakeCapable": core.IsSurfaceVoiceWakeCapable(adapter.AdapterKind()),
			"boundSessions":    len(bindings),
			"daemonRunning":    core.IsVoiceBridgeDaemonRunning(platformFilter),
		}
		if jsonOut {
			return json.NewEncoder(os.Stdout).Encode(out)
		}
		fmt.Printf("Голосовой мост %s готов (привязанных сессий: %d).\n", adapter.AdapterKind(), len(bindings))
		return nil
	}

	lockFile, err := core.AcquireVoiceBridgeLock(platformFilter)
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
		endpoint = runtime.VoiceBridgeEndpoint()
	}
	var bridge *core.ConnectorVoiceBridge
	bridge, err = core.NewConnectorVoiceBridge(core.VoiceBridgeOptions{
		Endpoint:  endpoint,
		TLSConfig: runtime.VoiceBridgeTLSConfig(),
		AuthProvider: func(c context.Context) (core.VoiceBridgeAuth, error) {
			auth, latest, lerr := runtime.LoadVoiceBridgeState(c, platformFilter)
			if lerr == nil && bridge != nil {
				_ = bridge.UpdateBindings(latest)
			}
			return auth, lerr
		},
		RefreshAuthProvider: func(c context.Context) (core.VoiceBridgeAuth, error) {
			auth, latest, lerr := runtime.LoadVoiceBridgeStateWithOptions(c, platformFilter, true)
			if lerr == nil && bridge != nil {
				_ = bridge.UpdateBindings(latest)
			}
			return auth, lerr
		},
		ReloadLocalSessions: func(c context.Context) ([]core.BridgeSessionBinding, error) {
			_, latest, lerr := runtime.LoadVoiceBridgeState(c, platformFilter)
			return latest, lerr
		},
		DiscoverAccountSessions: func(accountSessions []core.AccountSessionHint) []core.BridgeSessionBinding {
			return core.MatchAccountSessionsToLocal(platformFilter, accountSessions, core.ScanLocalConversations(platformFilter))
		},
		Adapter:              adapter,
		InitialSessions:      bindings,
		ExitWhenZeroSessions: autoExit,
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

func runVoiceCLIAction(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: nearic voice wait [--session ID] [--timeout SEC] [--json] | nearic voice reply --turn ID [--stdin | TEXT...] [--json]")
	}
	switch args[0] {
	case "wait":
		var sessionID string
		timeout := 120 * time.Second
		jsonOut := false
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--json":
				jsonOut = true
			case "--session":
				if i+1 >= len(args) {
					return fmt.Errorf("missing value for --session")
				}
				i++
				sessionID = strings.TrimSpace(args[i])
			case "--timeout":
				if i+1 >= len(args) {
					return fmt.Errorf("missing value for --timeout")
				}
				i++
				sec, err := strconv.Atoi(strings.TrimSuffix(strings.TrimSpace(args[i]), "s"))
				if err != nil || sec <= 0 || sec > 600 {
					return fmt.Errorf("invalid --timeout seconds (expected 1..600)")
				}
				timeout = time.Duration(sec) * time.Second
			default:
				return fmt.Errorf("usage: nearic voice wait [--session ID] [--timeout SEC] [--json]")
			}
		}
		if sessionID == "" {
			if statusReq, err := commandRequest([]string{"status"}); err == nil && statusReq.Platform != "" && statusReq.Platform != "conflict" {
				origin := os.Getenv("NEARIC_ORIGIN")
				if origin == "" {
					origin = "https://nearic.ru"
				}
				if client, cerr := serviceClient(os.Getenv("NEARIC_CA_FILE")); cerr == nil {
					if rt, rerr := core.NewRuntime(origin, client); rerr == nil {
						res := rt.Handle(ctx, statusReq)
						if sid, ok := res["sessionId"].(string); ok && strings.TrimSpace(sid) != "" {
							sessionID = strings.TrimSpace(sid)
						}
					}
				}
			}
		}
		turn, err := core.WaitVoiceTurnCLI(ctx, sessionID, timeout)
		if err != nil {
			return err
		}
		if jsonOut {
			return json.NewEncoder(os.Stdout).Encode(turn)
		}
		if turn.Outcome == "timeout" {
			fmt.Println("Таймаут ожидания голосовой реплики с BOX.")
			return nil
		}
		fmt.Printf("[%s] %s\n", turn.TurnID, turn.Transcript)
		return nil

	case "reply":
		var turnID string
		readStdin := false
		jsonOut := false
		var textParts []string
		for i := 1; i < len(args); i++ {
			switch args[i] {
			case "--json":
				jsonOut = true
			case "--stdin":
				readStdin = true
			case "--turn":
				if i+1 >= len(args) {
					return fmt.Errorf("missing value for --turn")
				}
				i++
				turnID = strings.TrimSpace(args[i])
			default:
				textParts = append(textParts, args[i])
			}
		}
		text := strings.TrimSpace(strings.Join(textParts, " "))
		if readStdin || text == "-" {
			raw, err := io.ReadAll(io.LimitReader(os.Stdin, 512*1024))
			if err != nil {
				return err
			}
			text = strings.TrimSpace(string(raw))
		}
		if turnID == "" || text == "" {
			return fmt.Errorf("usage: nearic voice reply --turn TURN_ID [--stdin | TEXT...] [--json]")
		}
		res, err := core.ReplyVoiceTurnCLI(ctx, turnID, text)
		if err != nil {
			return err
		}
		if jsonOut {
			return json.NewEncoder(os.Stdout).Encode(res)
		}
		fmt.Println("Ответ отправлен на Nearic BOX.")
		return nil
	default:
		return fmt.Errorf("usage: nearic voice wait | reply")
	}
}
