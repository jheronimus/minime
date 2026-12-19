// Command minime is the launcher. It currently runs the platform refresh alone,
// so the endpoint detection can be checked on a device before the UI exists.
package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/jheronimus/minime/launcher/platform"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	path := filepath.Join(os.Getenv("HOME"), ".minime", "platform.json")
	p, err := platform.Load(path)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}

	report := func() {
		fmt.Printf("audio=%s video=%s brightness=%d volume=%d wifi=%v bt=%v\n",
			p.Audio, p.Video, p.Brightness, p.Volume, p.WiFi, p.Bluetooth)
		fmt.Printf("hdmi=%v headphones=%v bt-audio=%v charger=%v battery=%d\n",
			p.HDMI, p.Headphones, p.BluetoothAudio, p.Charger, p.Battery)
		for _, c := range p.Storage {
			fmt.Printf("card: %s %s\n", c.Root, c.Device)
		}
		for _, g := range p.Controls {
			fmt.Printf("pad: %s %s\n", g.Device, g.Name)
		}
	}

	report()
	platform.Loop(ctx, p, report)
}
