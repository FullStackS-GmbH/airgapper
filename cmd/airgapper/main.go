// Package main is the entrypoint for the Universal Airgapper CLI. Build-time
// variables (version, commit, date) are injected via ldflags.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/fullstacks-gmbh/airgapper/internal/cli"
)

// Set via ldflags at build time.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	os.Exit(run())
}

// run executes the CLI and returns the process exit code.
//
// The first SIGINT or SIGTERM cancels the run context instead of killing the
// process: running copies and scanners are stopped (scanners run in their own
// process group, so a terminal's Ctrl-C would not reach them otherwise) and the
// report of what was synced so far is still printed. After that the default
// signal behavior is restored, so a second signal terminates immediately.
func run() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	cmd := cli.NewRootCmd(version, commit, date)
	if err := cmd.ExecuteContext(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return cli.ExitCode(err)
	}
	return 0
}
