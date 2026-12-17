// pulse.go is the launcher's PipeWire/PulseAudio client. The audio domain
// needs four things from the sound server — the default sink's volume, the
// sink for a route, moving our own streams onto it, and muting — and all four
// are method calls on the same server oto already plays through. Talking to it
// directly keeps the hot volume path off fork+exec: a held volume key repeats
// every 60ms, and each `pactl` invocation is a process spawn on a Cortex-A53.
//
// The ALSA codec controls stay in audio.go: those are board-specific mixer
// switches that no sound server exposes, not server state.
package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/jfreymuth/pulse"
	"github.com/jfreymuth/pulse/proto"
)

// pulseServer lazily holds the connection to the sound server. The launcher may
// start before PipeWire, so a failed connect is retried on the next call rather
// than failing boot; every method degrades to "no sound server" instead of
// aborting the caller.
type pulseServer struct {
	mu     sync.Mutex
	client *pulse.Client
	closed bool
}

// conn returns the live client, dialing on first use.
func (p *pulseServer) conn() (*pulse.Client, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, errors.New("pulse: closed")
	}
	if p.client != nil {
		return p.client, nil
	}
	c, err := pulse.NewClient(pulse.ClientApplicationName("minime"))
	if err != nil {
		return nil, err
	}
	p.client = c
	return c, nil
}

// close drops the connection; later calls report a closed server.
func (p *pulseServer) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	if p.client != nil {
		p.client.Close()
		p.client = nil
	}
}

// setVolume sets the default sink's volume to a 0-100 level and unmutes it.
func (p *pulseServer) setVolume(level int) error {
	c, err := p.conn()
	if err != nil {
		return err
	}
	sink, err := defaultSinkInfo(c)
	if err != nil {
		return err
	}
	vols := make(proto.ChannelVolumes, len(sink.ChannelMap))
	v := proto.LinearVolume(float64(level) / 100)
	for i := range vols {
		vols[i] = v
	}
	if err := c.RawRequest(&proto.SetSinkMute{SinkIndex: sink.SinkIndex, Mute: false}, nil); err != nil {
		return fmt.Errorf("unmute sink: %w", err)
	}
	return c.RawRequest(&proto.SetSinkVolume{SinkIndex: sink.SinkIndex, ChannelVolumes: vols}, nil)
}

// setMuted mutes or unmutes the default sink, used for level zero where the
// codec path would otherwise still pass audio at its last gain.
func (p *pulseServer) setMuted(muted bool) error {
	c, err := p.conn()
	if err != nil {
		return err
	}
	sink, err := defaultSinkInfo(c)
	if err != nil {
		return err
	}
	return c.RawRequest(&proto.SetSinkMute{SinkIndex: sink.SinkIndex, Mute: muted}, nil)
}

// volume reports the default sink's average volume as a 0-100 level.
func (p *pulseServer) volume() (int, bool) {
	c, err := p.conn()
	if err != nil {
		return 0, false
	}
	sink, err := defaultSinkInfo(c)
	if err != nil {
		return 0, false
	}
	return sinkVolumePercent(sink.ChannelVolumes)
}

// defaultSinkInfo asks the server for its default sink, which carries the
// channel volumes the routing and volume paths need.
func defaultSinkInfo(c *pulse.Client) (*proto.GetSinkInfoReply, error) {
	var info proto.GetSinkInfoReply
	if err := c.RawRequest(&proto.GetSinkInfo{SinkIndex: proto.Undefined}, &info); err != nil {
		return nil, fmt.Errorf("default sink: %w", err)
	}
	return &info, nil
}

// route makes the sink matching the route the default and moves this process's
// streams onto it. PipeWire owns the graph, so this is the whole route change
// as far as the sound server is concerned; the codec switches are in audio.go.
func (p *pulseServer) route(route AudioRoute, btAddr string) error {
	c, err := p.conn()
	if err != nil {
		return err
	}
	var sinks proto.GetSinkInfoListReply
	if err := c.RawRequest(&proto.GetSinkInfoList{}, &sinks); err != nil {
		return fmt.Errorf("list sinks: %w", err)
	}
	names := make([]string, len(sinks))
	indexes := make(map[string]uint32, len(sinks))
	for i, s := range sinks {
		names[i] = s.SinkName
		indexes[s.SinkName] = s.SinkIndex
	}
	name := chooseSink(names, route, btAddr)
	if name == "" {
		return fmt.Errorf("no %s sink", route)
	}
	if err := c.RawRequest(&proto.SetDefaultSink{SinkName: name}, nil); err != nil {
		return fmt.Errorf("set default sink %q: %w", name, err)
	}
	var inputs proto.GetSinkInputInfoListReply
	if err := c.RawRequest(&proto.GetSinkInputInfoList{}, &inputs); err != nil {
		return fmt.Errorf("list sink inputs: %w", err)
	}
	for _, in := range inputs {
		if !ownedSinkInput(in.Properties) {
			continue
		}
		if err := c.RawRequest(&proto.MoveSinkInput{
			SinkInputIndex: in.SinkInputIndex,
			DeviceIndex:    indexes[name],
		}, nil); err != nil {
			return fmt.Errorf("move sink input %d: %w", in.SinkInputIndex, err)
		}
	}
	return nil
}

// sinkVolumePercent converts the server's channel volumes to the 0-100 scale
// the menus and the OSD pill use.
func sinkVolumePercent(vols proto.ChannelVolumes) (int, bool) {
	if len(vols) == 0 {
		return 0, false
	}
	return int(vols.Avg().Linear()*100 + 0.5), true
}

// ownedSinkInput reports whether a stream belongs to this launcher, so a route
// change moves the game and the interface sounds together and leaves every
// other application alone. The process id is the reliable half; the
// application name covers streams the server reports without a pid.
func ownedSinkInput(props proto.PropList) bool {
	if entry, ok := props["application.process.id"]; ok && entry.String() == strconv.Itoa(os.Getpid()) {
		return true
	}
	if entry, ok := props["application.name"]; ok && entry.String() == "minime" {
		return true
	}
	return false
}

// chooseSink picks the sink name that matches the route. Bluetooth sinks are
// named bluez_output.<address with underscores>.<profile>; HDMI and analog
// sinks carry those words in their ALSA-derived names.
func chooseSink(names []string, route AudioRoute, btAddr string) string {
	var bluezFallback string
	addrPrefix := "bluez_output." + strings.ToLower(strings.ReplaceAll(btAddr, ":", "_"))
	for _, name := range names {
		lower := strings.ToLower(name)
		switch route {
		case AudioRouteBluetooth:
			if btAddr != "" && strings.HasPrefix(lower, addrPrefix) {
				return name
			}
			if bluezFallback == "" && strings.Contains(lower, "bluez_output.") {
				bluezFallback = name
			}
		case AudioRouteHDMI:
			if strings.Contains(lower, "hdmi") {
				return name
			}
		default:
			if strings.Contains(lower, "bluez") || strings.Contains(lower, "hdmi") {
				continue
			}
			return name
		}
	}
	return bluezFallback
}
