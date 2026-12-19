package platform

import "testing"

// TestTVConnectedNeverUsesSpeakers pins the rule that a device plugged into a
// TV never plays through its own speakers, with or without headphones.
func TestTVConnectedNeverUsesSpeakers(t *testing.T) {
	for _, headphones := range []bool{false, true} {
		for _, bluetooth := range []bool{false, true} {
			p := &Platform{HDMI: true, Headphones: headphones, BluetoothAudio: bluetooth}
			if got := resolveAudio(p); got == AudioSpeakers {
				t.Fatalf("hdmi=true headphones=%v bluetooth=%v: got speakers", headphones, bluetooth)
			}
		}
	}
}

// TestHeadphonesBeatBluetooth pins the order: a cable is deliberate, and a
// headset whose battery dies must not move the sound mid-session.
func TestHeadphonesBeatBluetooth(t *testing.T) {
	p := &Platform{Headphones: true, BluetoothAudio: true}
	if got := resolveAudio(p); got != AudioHeadphones {
		t.Fatalf("wired and bluetooth attached: got %s, want headphones", got)
	}
}

// TestBluetoothBeatsHDMI pins the order for a paired headset with a TV attached.
func TestBluetoothBeatsHDMI(t *testing.T) {
	p := &Platform{HDMI: true, BluetoothAudio: true}
	if got := resolveAudio(p); got != AudioBluetooth {
		t.Fatalf("hdmi and bluetooth attached: got %s, want bluetooth", got)
	}
}

// TestSpeakersWhenNothingIsAttached pins the fallback.
func TestSpeakersWhenNothingIsAttached(t *testing.T) {
	if got := resolveAudio(&Platform{}); got != AudioSpeakers {
		t.Fatalf("nothing attached: got %s, want speakers", got)
	}
}

// TestHDMIVideoLeavesAudioAlone pins that video and audio are separate choices:
// a TV changes where the picture goes and not what the audio endpoint is.
func TestHDMIVideoLeavesAudioAlone(t *testing.T) {
	p := &Platform{HDMI: true, Headphones: true}
	if got := resolveVideo(p); got != VideoHDMI {
		t.Fatalf("hdmi attached: got video %s", got)
	}
	if got := resolveAudio(p); got != AudioHeadphones {
		t.Fatalf("hdmi with headphones: got audio %s", got)
	}
}

// TestPanelWithoutTV pins the fallback display.
func TestPanelWithoutTV(t *testing.T) {
	if got := resolveVideo(&Platform{}); got != VideoPanel {
		t.Fatalf("no hdmi: got video %s", got)
	}
}

// TestSaveKeepsOnlyPreferences pins that the settings file carries the four user
// preferences and nothing read from the OS.
func TestSaveKeepsOnlyPreferences(t *testing.T) {
	path := t.TempDir() + "/platform.json"
	p := &Platform{Brightness: 30, Volume: 70, WiFi: true, HDMI: true, Battery: 42}
	if err := p.Save(path); err != nil {
		t.Fatal(err)
	}

	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Brightness != 30 || got.Volume != 70 || !got.WiFi {
		t.Fatalf("preferences did not survive: %+v", got)
	}
	if got.HDMI || got.Battery != 0 {
		t.Fatalf("detected hardware leaked into the settings file: %+v", got)
	}
}

// TestLoadMissingFileIsFirstBoot pins that an absent settings file is not an
// error and yields the coded defaults.
func TestLoadMissingFileIsFirstBoot(t *testing.T) {
	got, err := Load(t.TempDir() + "/absent.json")
	if err != nil {
		t.Fatalf("missing file reported an error: %v", err)
	}
	if got.Volume == 0 {
		t.Fatal("defaults were not applied")
	}
}
