// Command platform prints what the platform loop resolves on this device. It is
// the on-device check for detection: it touches no panel and no card.
package main

import (
	"context"
	"flag"
	"os"
	"os/signal"
	"syscall"

	"github.com/jheronimus/minime/platform"
)

func main() {
	once := flag.Bool("once", false, "probe once and exit")
	flag.Parse()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	voice := platform.DryRun{}
	if *once {
		platform.Once(ctx, voice)
		return
	}
	platform.Loop(ctx, voice)
}
