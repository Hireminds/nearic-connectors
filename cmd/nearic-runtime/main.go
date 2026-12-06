package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"time"

	"github.com/Hireminds/nearic-connectors/internal/codex"
	"github.com/Hireminds/nearic-connectors/internal/core"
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
		fmt.Println("nearic login | account | connect [--session NAME] [--transfer TOKEN] | status | sessions | ping | continue | cancel | disconnect | logout | mcp | --version\nUse --device ID or --request-id ID for an operation. Append --json for a single noninteractive step.")
		return nil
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
	case "account":
		if len(args) != 1 {
			return fmt.Errorf("usage: nearic account")
		}
		return json.NewEncoder(os.Stdout).Encode(runtime.Handle(ctx, core.RuntimeRequest{Action: "account"}))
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
		return json.NewEncoder(os.Stdout).Encode(result)
	}
	return json.NewEncoder(os.Stdout).Encode(runtime.Handle(ctx, q))
}

func login(ctx context.Context, r *core.Runtime) error {
	shown := false
	for {
		result := r.Login(ctx)
		switch result["outcome"] {
		case "authorized":
			fmt.Println("Signed in to Nearic.")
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
			if result["outcome"] == "installation_unavailable" {
				return fmt.Errorf("Nearic login (%s): %s", result["stage"], result["message"])
			}
			return fmt.Errorf("Nearic login: %s", result["outcome"])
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
