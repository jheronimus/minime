// Command minime is the launcher. It currently runs the platform loop alone, so
// the endpoint detection can be checked on a device before the UI exists.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/jheronimus/minime/launcher/platform"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	platform.Loop(ctx, platform.DryRun{})
}
