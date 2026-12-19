package platform

import "testing"

// sinks are the names PipeWire reports on this device: the codec keeps an
// opaque name, and the Bluetooth and HDMI sinks are named after their device.
var sinks = []string{
	"alsa_output.platform-soc_audio.stereo-fallback",
	"bluez_output.C8_7F_54_DC_DE_2C.1",
	"alsa_output.platform-hdmi.stereo-fallback",
}

// TestSpeakersPickTheCodecSink pins the default route: the sink that is neither
// Bluetooth nor HDMI.
func TestSpeakersPickTheCodecSink(t *testing.T) {
	got := sinkFor(sinks, AudioSpeakers)
	want := "alsa_output.platform-soc_audio.stereo-fallback"
	if got != want {
		t.Fatalf("speakers: got %q, want %q", got, want)
	}
}

// TestHeadphonesPickTheCodecSink pins that the jack does not move the stream off
// the codec: the socket is wired to the same sink.
func TestHeadphonesPickTheCodecSink(t *testing.T) {
	if got, want := sinkFor(sinks, AudioHeadphones), sinkFor(sinks, AudioSpeakers); got != want {
		t.Fatalf("headphones: got %q, want %q", got, want)
	}
}

// TestHDMIPicksTheHDMISink pins the TV route.
func TestHDMIPicksTheHDMISink(t *testing.T) {
	got := sinkFor(sinks, AudioHDMI)
	want := "alsa_output.platform-hdmi.stereo-fallback"
	if got != want {
		t.Fatalf("hdmi: got %q, want %q", got, want)
	}
}

// TestBluetoothPicksTheBluezSink pins the headset route.
func TestBluetoothPicksTheBluezSink(t *testing.T) {
	got := sinkFor(sinks, AudioBluetooth)
	want := "bluez_output.C8_7F_54_DC_DE_2C.1"
	if got != want {
		t.Fatalf("bluetooth: got %q, want %q", got, want)
	}
}

// TestAbsentEndpointReportsNoSink pins that a missing endpoint is an error the
// caller can see, not a silent fallback to the speakers.
func TestAbsentEndpointReportsNoSink(t *testing.T) {
	codecOnly := []string{"alsa_output.platform-soc_audio.stereo-fallback"}
	if got := sinkFor(codecOnly, AudioHDMI); got != "" {
		t.Fatalf("hdmi without an hdmi sink: got %q, want empty", got)
	}
	if got := sinkFor(codecOnly, AudioBluetooth); got != "" {
		t.Fatalf("bluetooth without a bluez sink: got %q, want empty", got)
	}
}

// TestSinkOrderDoesNotMatter pins that selection is by name, not by position.
func TestSinkOrderDoesNotMatter(t *testing.T) {
	reversed := []string{sinks[2], sinks[1], sinks[0]}
	for _, route := range []Route{AudioSpeakers, AudioHDMI, AudioBluetooth} {
		if sinkFor(sinks, route) != sinkFor(reversed, route) {
			t.Fatalf("%s: selection depends on sink order", route)
		}
	}
}
