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
		fmt.Println("nearic login | mcp | connect | ping | continue | cancel | --version")
		return nil
	}
	if args[0] == "--version" {
		fmt.Println(version)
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
	var q core.RuntimeRequest
	switch args[0] {
	case "login":
		if len(args) != 1 {
			return fmt.Errorf("usage: nearic login")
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
	case "connect", "ping", "continue", "cancel":
		q, err = claudeRequest(args)
		if err != nil {
			return err
		}
		if thread := os.Getenv("CODEX_THREAD_ID"); thread != "" {
			if os.Getenv("CLAUDE_CODE_SESSION_ID") != "" {
				return json.NewEncoder(os.Stdout).Encode(core.RuntimeResult{"outcome": "context_unverified"})
			}
			q.Platform = "codex"
			q.Conversation = thread
			q.Profile, err = codex.RuntimeProfile()
			if err != nil {
				return json.NewEncoder(os.Stdout).Encode(core.RuntimeResult{"outcome": "context_unverified"})
			}
		}
	default:
		return fmt.Errorf("unknown command, see nearic --help")
	}
	return json.NewEncoder(os.Stdout).Encode(runtime.Handle(ctx, q))
}

func login(ctx context.Context, r *core.Runtime) error {
	shown := false
	for {
		result := r.Login(ctx)
		switch result["outcome"] {
		case "authorized":
			fmt.Println("Nearic connected.")
			return nil
		case "authorization_pending":
			if !shown {
				fmt.Printf("Open %s\nCode %s\nInstallation %s\nFingerprint %s\n", result["verificationUri"], result["userCode"], result["installationId"], result["fingerprint"])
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
