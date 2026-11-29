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
		return codex.RunSSH(ctx, os.Stdin, os.Stdout, os.Stderr, version, args)
	}
	return errors.New("usage: nearic --version | {admission|check|login} INSTALLATION | codex INSTALLATION [resume THREAD] PROMPT")
}
