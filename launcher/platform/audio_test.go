package platform

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/jfreymuth/pulse/proto"
	"github.com/jheronimus/minime/launcher/settings"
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
	a.route.Store(int32(AudioRouteHDMI))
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
	a.route.Store(int32(AudioRouteSpeakers))
	if !a.AddVolume(10) {
		t.Fatal("handheld route should move the volume again")
	}
}

// TestRouteSinkLevelPolicy pins each route's volume policy: HDMI owns the
// sink level at full scale while the others follow the saved user level, and
// only the Bluetooth and HDMI routes mute the codec path.
func TestRouteSinkLevelPolicy(t *testing.T) {
	if AudioRouteHDMI.ownsVolume() {
		t.Fatal("HDMI must own its sink level")
	}
	if got := AudioRouteHDMI.sinkLevel(0); got != 100 {
		t.Fatalf("HDMI sinkLevel(0) = %d%%, want the 100%% pin", got)
	}
	for _, route := range []AudioRoute{AudioRouteSpeakers, AudioRouteHeadphones, AudioRouteBluetooth} {
		if !route.ownsVolume() {
			t.Fatalf("%s must follow the user volume", route)
		}
		if got := route.sinkLevel(30); got != 30 {
			t.Fatalf("%s sinkLevel(30) = %d%%, want 30%%", route, got)
		}
	}
	for _, route := range []AudioRoute{AudioRouteBluetooth, AudioRouteHDMI} {
		if !route.spec().muteCodec {
			t.Fatalf("%s must mute the codec path", route)
		}
	}
	for _, route := range []AudioRoute{AudioRouteSpeakers, AudioRouteHeadphones} {
		if route.spec().muteCodec {
			t.Fatalf("%s must keep the codec path live", route)
		}
	}
}

// TestSetVolumeQueuesWithoutMixerControl keeps the sink write independent of
// the codec mixer probe: boards with no amixer control still set the sink.
func TestSetVolumeQueuesWithoutMixerControl(t *testing.T) {
	a := &Audio{volCh: make(chan int, 1)}
	a.setVolume(42, false)
	select {
	case got := <-a.volCh:
		if got != 42 {
			t.Fatalf("queued level = %d%%, want 42", got)
		}
	default:
		t.Fatal("setVolume did not queue a sink level")
	}
}

// TestRestoreVolumeRoundTrip pins the boot path: setVolume persists the level,
// a reloaded store hands it back through Restore, and RestoreVolume applies it
// without an OSD or a store write-back.
func TestRestoreVolumeRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	s1 := settings.NewSettingsStore(path)
	a1 := &Audio{settings: s1}
	a1.setVolume(65, false)

	s2 := settings.NewSettingsStore(path)
	a2 := &Audio{settings: s2}
	s2.Restore(settings.BootSinks{Volume: a2.RestoreVolume})
	if got := a2.volume(); got != 65 {
		t.Fatalf("restored volume = %d, want 65", got)
	}
	if v := s2.Snapshot().Volume; v == nil || *v != 65 {
		t.Fatalf("persisted volume = %v, want 65", v)
	}
}
