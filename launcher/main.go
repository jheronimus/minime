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

	platform.Loop(ctx, func(s platform.State) {
		println("video:", s.Video().String(), "audio:", s.Audio().String())
		for _, p := range s.Pads {
			println("pad:", p.Device, p.Name)
		}
		for _, c := range s.Cards {
			println("card:", c.Root, c.Device)
		}
	})
}
