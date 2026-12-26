package platform

import (
	"os"
	"strconv"
	"testing"

	"github.com/jfreymuth/pulse/proto"
)

func TestChooseAudioRoutePriority(t *testing.T) {
	tests := []struct {
		name                 string
		headphones, bt, hdmi bool
		want                 AudioRoute
	}{
		{"speakers", false, false, false, AudioRouteSpeakers},
		{"hdmi", false, false, true, AudioRouteHDMI},
		{"jack beats hdmi", true, false, true, AudioRouteHeadphones},
		{"bluetooth beats hdmi", false, true, true, AudioRouteBluetooth},
		{"jack beats bluetooth", true, true, false, AudioRouteHeadphones},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chooseAudioRoute(tt.headphones, tt.bt, tt.hdmi); got != tt.want {
				t.Fatalf("chooseAudioRoute(%v,%v,%v) = %v, want %v", tt.headphones, tt.bt, tt.hdmi, got, tt.want)
			}
		})
	}
}

func TestVolumeStepsAndPill(t *testing.T) {
	var shown []int
	a := &Audio{volumeLevel: 100}
	a.notify = func(o Notice) { shown = append(shown, o.Value) }

	if !a.AddVolume(-10) {
		t.Fatal("a real move should report a change")
	}
	if got := a.volume(); got != 90 {
		t.Fatalf("after -10%% = %d%%, want 90", got)
	}

	// A move that reaches the ceiling still counts; a move already at it is a
	// no-op and stays silent.
	if !a.AddVolume(10) {
		t.Fatal("90%% -> 100%% should report a change")
	}
	if a.AddVolume(10) {
		t.Fatal("clamped move should report no change")
	}
	if got := a.volume(); got != 100 {
		t.Fatalf("clamped volume = %d%%, want 100", got)
	}

	// Only moves that actually change the level show the pill.
	if len(shown) != 2 || shown[0] != 90 || shown[1] != 100 {
		t.Fatalf("pill shown for %v, want [90 100]", shown)
	}

	// Boot restore and route changes are silent: no pill.
	a.setVolume(0, false)
	if len(shown) != 2 {
		t.Fatalf("silent set showed %d pills, want 2", len(shown))
	}
	if got := a.volume(); got != 0 {
		t.Fatalf("level after 0%% = %d, want 0", got)
	}

	// A move below zero is clamped and therefore silent, and AddVolume needs
	// neither a mixer control nor a settings store to answer.
	if a.AddVolume(-5) {
		t.Fatal("move below zero should report no change")
	}
	if got := a.volume(); got != 0 {
		t.Fatalf("negative clamp = %d%%, want 0", got)
	}
}
func TestChooseSinkPicksByRoute(t *testing.T) {
	sinks := []string{
		"alsa_output.platform-rt5651.hdmi-stereo",
		"alsa_output.platform-rt5651.stereo-fallback",
		"bluez_output.AA_BB_CC_44_55_66.1",
		"bluez_output.11_22_33_44_55_66.1",
	}

	tests := []struct {
		name   string
		route  AudioRoute
		btAddr string
		want   string
	}{
		{"speakers skip hdmi and bluez", AudioRouteSpeakers, "", "alsa_output.platform-rt5651.stereo-fallback"},
		{"headphones use the analog sink", AudioRouteHeadphones, "", "alsa_output.platform-rt5651.stereo-fallback"},
		{"hdmi", AudioRouteHDMI, "", "alsa_output.platform-rt5651.hdmi-stereo"},
		{"bluetooth by address", AudioRouteBluetooth, "AA:BB:CC:44:55:66", "bluez_output.AA_BB_CC_44_55_66.1"},
		{"bluetooth keeps the first bluez sink when the address is absent", AudioRouteBluetooth, "", "bluez_output.AA_BB_CC_44_55_66.1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := chooseSink(sinks, tt.route, tt.btAddr); got != tt.want {
				t.Errorf("chooseSink(%v, %q) = %q, want %q", tt.route, tt.btAddr, got, tt.want)
			}
		})
	}
}

func TestChooseSinkReportsNothingWhenTheRouteHasNoSink(t *testing.T) {
	// A Bluetooth route with only analog sinks must not silently fall back to
	// the speakers: the caller turns an empty name into a retried error.
	if got := chooseSink([]string{"alsa_output.pci.stereo"}, AudioRouteBluetooth, "AA:BB:CC:DD:EE:FF"); got != "" {
		t.Errorf("chooseSink = %q, want no sink", got)
	}
	if got := chooseSink(nil, AudioRouteHDMI, ""); got != "" {
		t.Errorf("chooseSink over no sinks = %q, want no sink", got)
	}
}

func TestSinkVolumePercent(t *testing.T) {
	mk := func(v float64, n int) proto.ChannelVolumes {
		vols := make(proto.ChannelVolumes, n)
		for i := range vols {
			vols[i] = proto.LinearVolume(v)
		}
		return vols
	}
	tests := []struct {
		name string
		vols proto.ChannelVolumes
		want int
		ok   bool
	}{
		{"empty has no level", nil, 0, false},
		{"full", mk(1, 2), 100, true},
		{"half", mk(0.5, 2), 50, true},
		{"silent", mk(0, 2), 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := sinkVolumePercent(tt.vols)
			if ok != tt.ok || got != tt.want {
				t.Errorf("sinkVolumePercent = (%d, %v), want (%d, %v)", got, ok, tt.want, tt.ok)
			}
		})
	}
}

func TestOwnedSinkInputMatchesThisProcessOnly(t *testing.T) {
	own := proto.PropList{"application.process.id": proto.PropListString(strconv.Itoa(os.Getpid()))}
	if !ownedSinkInput(own) {
		t.Error("this process's stream was not claimed")
	}
	byName := proto.PropList{"application.name": proto.PropListString("minime")}
	if !ownedSinkInput(byName) {
		t.Error("a minime stream without a pid was not claimed")
	}
	foreign := proto.PropList{
		"application.process.id": proto.PropListString("1"),
		"application.name":       proto.PropListString("mpv"),
	}
	if ownedSinkInput(foreign) {
		t.Error("another application's stream was claimed")
	}
	if ownedSinkInput(nil) {
		t.Error("a stream with no properties was claimed")
	}
}

// TestTVRouteOwnsItsVolume covers the TV route: a display controls its own
// gain, so the launcher pins the sink at full scale and the volume keys stand
// down instead of fighting the remote.
func TestTVRouteOwnsItsVolume(t *testing.T) {
	var shown int
	a := &Audio{volumeLevel: 60}
	a.notify = func(o Notice) { shown++ }

	// A handheld route keeps the keys live.
	if !a.AddVolume(10) {
		t.Fatal("handheld route should move the volume")
	}
	if got := a.volume(); got != 70 {
		t.Fatalf("after +10%% = %d%%, want 70", got)
	}

	// The TV route takes the keys away and pins the sink at full scale.
	a.fixedLevel.Store(true)
	a.queueLevel(100)
	if a.AddVolume(-20) {
		t.Fatal("a TV route must ignore volume moves")
	}
	if got := a.volume(); got != 70 {
		t.Fatalf("saved level = %d%%, want 70 untouched by the TV pin", got)
	}

	// The pin is a route property, not a user change: no pill either way.
	if shown != 1 {
		t.Fatalf("pill shown %d times, want 1 (the handheld move only)", shown)
	}

	// Unplugging the TV hands the keys back.
	a.fixedLevel.Store(false)
	if !a.AddVolume(10) {
		t.Fatal("handheld route should move the volume again")
	}
}

// TestRouteVolumeAppliesToTheNewSink covers the post-route level: the TV sink is
// pinned at full scale even when the saved handheld volume is zero, so the
// saved level must never be re-applied on top of the pin; other routes get the
// saved level back.
func TestRouteVolumeAppliesToTheNewSink(t *testing.T) {
	a := &Audio{volumeLevel: 0, mixerControl: "Line Out", volCh: make(chan int, 4)}
	next := func() int {
		t.Helper()
		select {
		case v := <-a.volCh:
			return v
		default:
			t.Fatal("no level queued")
			return 0
		}
	}

	a.applyRouteVolume(AudioRouteHDMI)
	if got := next(); got != 100 {
		t.Fatalf("HDMI queued level = %d%%, want the 100%% pin", got)
	}
	if got := a.volume(); got != 0 {
		t.Fatalf("HDMI pin changed the saved level to %d%%, want 0 untouched", got)
	}

	a.volumeLevel = 30
	a.applyRouteVolume(AudioRouteSpeakers)
	if got := next(); got != 30 {
		t.Fatalf("speakers queued level = %d%%, want the saved 30%%", got)
	}
}
