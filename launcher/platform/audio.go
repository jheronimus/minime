package platform

import (
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/ebitengine/oto/v3"
	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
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

// SetRoute makes the sink for a route the default, moves this process's streams
// onto it, and applies the current volume. The context keeps playing: PipeWire
// moves the stream rather than stopping it.
func (a *Audio) SetRoute(route Route, level int) error {
	var sinks proto.GetSinkInfoListReply
	if err := a.client.RawRequest(&proto.GetSinkInfoList{}, &sinks); err != nil {
		return fmt.Errorf("audio: list sinks: %w", err)
	}

	names := make([]string, len(sinks))
	indexes := make(map[string]uint32, len(sinks))
	channels := make(map[string]proto.ChannelMap, len(sinks))
	for i, s := range sinks {
		names[i] = s.SinkName
		indexes[s.SinkName] = s.SinkIndex
		channels[s.SinkName] = s.ChannelMap
	}

	name := sinkFor(names, route)
	if name == "" {
		return fmt.Errorf("audio: no sink for %s", route)
	}
	if err := a.client.RawRequest(&proto.SetDefaultSink{SinkName: name}, nil); err != nil {
		return fmt.Errorf("audio: set default sink %q: %w", name, err)
	}

	var inputs proto.GetSinkInputInfoListReply
	if err := a.client.RawRequest(&proto.GetSinkInputInfoList{}, &inputs); err != nil {
		return fmt.Errorf("audio: list sink inputs: %w", err)
	}
	for _, in := range inputs {
		if !owned(in.Properties) {
			continue
		}
		if err := a.client.RawRequest(&proto.MoveSinkInput{
			SinkInputIndex: in.SinkInputIndex,
			DeviceIndex:    indexes[name],
		}, nil); err != nil {
			return fmt.Errorf("audio: move sink input %d: %w", in.SinkInputIndex, err)
		}
	}

	// A sink PipeWire has just adopted is restored at its own level, so the
	// route change would silently undo the user's choice.
	return setSinkVolume(a.client, indexes[name], channels[name], level)
}

// NewPlayer returns a player that pulls from r through the shared context, so
// the core's sound and the launcher's own sounds take the same path to the
// sound server. The buffer is 60 ms, which is what a core's jitter needs.
func (a *Audio) NewPlayer(r io.Reader) *oto.Player {
	p := a.ctx.NewPlayer(r)
	p.SetBufferSize(sampleRate * 4 * 60 / 1000)
	return p
}

// SetVolume applies a 0-100 level to the default sink.
func (a *Audio) SetVolume(level int) error {
	var sink proto.GetSinkInfoReply
	if err := a.client.RawRequest(&proto.GetSinkInfo{SinkIndex: proto.Undefined}, &sink); err != nil {
		return fmt.Errorf("audio: default sink: %w", err)
	}
	return setSinkVolume(a.client, sink.SinkIndex, sink.ChannelMap, level)
}

// sinkFor picks the sink a route should play through, or "" when the route has
// no sink attached.
//
// The default route is whichever sink is not Bluetooth and not HDMI, which is
// the codec: PipeWire names the Bluetooth and HDMI sinks after their device, and
// the internal codec keeps an opaque name.
func sinkFor(sinks []string, route Route) string {
	for _, name := range sinks {
		lower := strings.ToLower(name)
		switch route {
		case AudioBluetooth:
			if strings.Contains(lower, "bluez_output.") {
				return name
			}
		case AudioHDMI:
			if strings.Contains(lower, "hdmi") {
				return name
			}
		default:
			if !strings.Contains(lower, "bluez") && !strings.Contains(lower, "hdmi") {
				return name
			}
		}
	}
	return ""
}

// setSinkVolume writes one level to every channel of a sink.
//
// The channel count comes from the sink's map, never from a volume list read
// back from the server: a suspended sink reports no channels, and a volume with
// no channels is applied as silence.
func setSinkVolume(c *pulse.Client, index uint32, channels proto.ChannelMap, level int) error {
	level = max(0, min(100, level))
	if len(channels) == 0 {
		return fmt.Errorf("audio: sink %d reports no channels", index)
	}
	if err := c.RawRequest(&proto.SetSinkMute{SinkIndex: index, Mute: level == 0}, nil); err != nil {
		return fmt.Errorf("audio: mute sink: %w", err)
	}
	if level == 0 {
		return nil
	}
	vols := make(proto.ChannelVolumes, len(channels))
	v := proto.LinearVolume(float64(level) / 100)
	for i := range vols {
		vols[i] = v
	}
	if err := c.RawRequest(&proto.SetSinkVolume{SinkIndex: index, ChannelVolumes: vols}, nil); err != nil {
		return fmt.Errorf("audio: set sink volume: %w", err)
	}
	return nil
}

// owned reports whether a stream belongs to this launcher.
func owned(props proto.PropList) bool {
	if entry, ok := props["application.process.id"]; ok && entry.String() == strconv.Itoa(os.Getpid()) {
		return true
	}
	if entry, ok := props["application.name"]; ok && entry.String() == appName {
		return true
	}
	return false
}

// resolveAudio keeps the order the rules require: wired headphones are
// deliberate and win, then Bluetooth, and the speakers are unreachable while a
// TV is connected.
func resolveAudio(p *Platform) Route {
	switch {
	case p.Headphones:
		return AudioHeadphones
	case p.BluetoothAudio:
		return AudioBluetooth
	case p.HDMI:
		return AudioHDMI
	default:
		return AudioSpeakers
	}
}
