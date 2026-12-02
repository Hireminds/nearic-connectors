package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"

	"github.com/Hireminds/nearic-connectors/internal/codex"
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
	return errors.New("usage: nearic --version | {admission|check|login} INSTALLATION | codex INSTALLATION [resume THREAD] PROMPT")
}
