// Package audio plays the launcher's sound and chooses which sink it comes out
// of.
//
// The context plays through PipeWire; the Pulse protocol moves it between sinks.
// Sound never waits on the route: a stream keeps playing while the graph moves
// it.
package audio

import (
	"fmt"

	"github.com/ebitengine/oto/v3"
	"github.com/jfreymuth/pulse"
)

const (
	sampleRate = 48000
	appName    = "minime"
)

// Audio is the open output: the sound-server connection and the player context.
type Audio struct {
	client *pulse.Client
	ctx    *oto.Context
}

// Open connects to the sound server and then creates the player context.
//
// The order is not arbitrary. Oto allows one context per process, sets that flag
// before it starts the driver, never clears it when the driver fails, and has no
// Close. Creating it while PipeWire is down would therefore silence the launcher
// for the rest of the process, so the connection is made first: it is cheap and
// safe to retry, and it is the thing that is actually unavailable at boot.
func Open() (*Audio, error) {
	client, err := pulse.NewClient(pulse.ClientApplicationName(appName))
	if err != nil {
		return nil, fmt.Errorf("audio: sound server: %w", err)
	}

	ctx, ready, err := oto.NewContext(&oto.NewContextOptions{
		SampleRate:      sampleRate,
		ChannelCount:    2,
		Format:          oto.FormatSignedInt16LE,
		ApplicationName: appName,
	})
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("audio: context: %w", err)
	}
	<-ready
	if err := ctx.Err(); err != nil {
		client.Close()
		return nil, fmt.Errorf("audio: context: %w", err)
	}
	return &Audio{client: client, ctx: ctx}, nil
}

// Close releases the sound server. The player context lives for the process,
// because Oto offers no teardown.
func (a *Audio) Close() error {
	a.client.Close()
	return nil
}
