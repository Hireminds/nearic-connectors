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
	"time"

	"github.com/Hireminds/nearic-connectors/internal/claude"
	"github.com/Hireminds/nearic-connectors/internal/codex"
	"github.com/Hireminds/nearic-connectors/internal/core"
	"github.com/Hireminds/nearic-connectors/internal/guidance"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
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
		return codex.ServeRuntime(ctx, os.Stdin, os.Stdout, version, runtime.Handle)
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

func runVoiceBridgeCLI(ctx context.Context, args []string) error {
	adapterName := "codex"
	checkOnly := false
	jsonOut := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "--daemon":
		case "--check":
			checkOnly = true
		case "--json":
			jsonOut = true
		case "--adapter":
			if i+1 >= len(args) {
				return fmt.Errorf("usage: nearic voice-bridge [--adapter codex|claude_code] [--daemon] [--check] [--json]")
			}
			i++
			adapterName = args[i]
		default:
			return fmt.Errorf("usage: nearic voice-bridge [--adapter codex|claude_code] [--daemon] [--check] [--json]")
		}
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

	var adapter core.VoiceRuntimeAdapter
	var closeAdapter func()
	platformFilter := "codex"
	switch adapterName {
	case "codex":
		platformFilter = "codex"
		ca := codex.NewVoiceAdapter(func(c context.Context) (codex.AppServerTransport, error) {
			return codex.SpawnAppServerTransport(c, os.Getenv("NEARIC_CODEX_BIN"))
		})
		adapter = ca
		closeAdapter = func() { _ = ca.Close() }
	case "claude", "claude_code":
		platformFilter = "claude"
		cla := claude.NewVoiceAdapterWithDir(func(c context.Context, convID, projectDir string) (claude.StreamProcess, error) {
			return claude.SpawnClaudeStreamProcessInDir(c, os.Getenv("NEARIC_CLAUDE_EXE"), convID, projectDir)
		})
		adapter = cla
		closeAdapter = func() { _ = cla.Close() }
	default:
		return fmt.Errorf("unsupported voice-bridge adapter %q", adapterName)
	}
	defer closeAdapter()

	_, bindings, err := runtime.LoadVoiceBridgeState(ctx, platformFilter)
	if err != nil {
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
		}
		if jsonOut {
			return json.NewEncoder(os.Stdout).Encode(out)
		}
		fmt.Printf("Голосовой мост %s готов (привязанных сессий: %d).\n", adapter.AdapterKind(), len(bindings))
		return nil
	}

	lockFile, err := core.AcquireVoiceBridgeLock(platformFilter)
	if err != nil {
		return err
	}
	defer lockFile.Close()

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
		DiscoverAccountSessions: func(accountSessions []core.AccountSessionHint) []core.BridgeSessionBinding {
			return core.MatchAccountSessionsToLocal(platformFilter, accountSessions, core.ScanLocalConversations(platformFilter))
		},
		Adapter:         adapter,
		InitialSessions: bindings,
	})
	if err != nil {
		return err
	}
	return bridge.Run(ctx)
}
