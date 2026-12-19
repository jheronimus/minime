package audio

import (
	"fmt"
	"os"
	"strconv"
	"strings"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"

	"github.com/jheronimus/minime/launcher/platform"
)

// sinkFor picks the sink a route should play through, or "" when the route has
// no sink attached.
//
// The default route is whichever sink is not Bluetooth and not HDMI, which is
// the codec: PipeWire names the Bluetooth and HDMI sinks after their device, and
// the internal codec keeps an opaque name.
func sinkFor(sinks []string, route platform.Route) string {
	for _, name := range sinks {
		lower := strings.ToLower(name)
		switch route {
		case platform.AudioBluetooth:
			if strings.Contains(lower, "bluez_output.") {
				return name
			}
		case platform.AudioHDMI:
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

// SetRoute makes the sink for a route the default, moves this process's streams
// onto it, and applies the current volume. The context keeps playing: PipeWire
// moves the stream rather than stopping it.
func (a *Audio) SetRoute(route platform.Route, level int) error {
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

// SetVolume applies a 0-100 level to the default sink.
func (a *Audio) SetVolume(level int) error {
	var sink proto.GetSinkInfoReply
	if err := a.client.RawRequest(&proto.GetSinkInfo{SinkIndex: proto.Undefined}, &sink); err != nil {
		return fmt.Errorf("audio: default sink: %w", err)
	}
	return setSinkVolume(a.client, sink.SinkIndex, sink.ChannelMap, level)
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
