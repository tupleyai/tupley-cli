// Command tupley checkpoints and restores coding agent sessions.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/tupleyai/tupley-cli/internal/bridge"
	"github.com/tupleyai/tupley-cli/internal/cli"
)

// version is set at build time.
var version = "dev"

func main() {
	if code, done := guardHook(os.Args[1:]); done {
		os.Exit(code)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(cli.Main(ctx, version, bridge.All(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}
