package platform

import "testing"

// TestTVConnectedNeverUsesSpeakers pins the rule that a device plugged into a
// TV never plays through its own speakers, with or without headphones.
func TestTVConnectedNeverUsesSpeakers(t *testing.T) {
	for _, headphones := range []bool{false, true} {
		for _, bluetooth := range []bool{false, true} {
			got := resolveAudio(Presence{HDMI: true, Jack: headphones, BluetoothAudio: bluetooth})
			if got == AudioSpeakers {
				t.Fatalf("hdmi=true jack=%v bluetooth=%v: got speakers", headphones, bluetooth)
			}
		}
	}
}

// TestHeadphonesBeatBluetooth pins the order: a cable is deliberate, and a
// headset whose battery dies must not move the sound mid-session.
func TestHeadphonesBeatBluetooth(t *testing.T) {
	got := resolveAudio(Presence{Jack: true, BluetoothAudio: true})
	if got != AudioHeadphones {
		t.Fatalf("wired and bluetooth attached: got %v, want headphones", got)
	}
}

// TestBluetoothBeatsHDMI pins the order for a paired headset with a TV attached.
func TestBluetoothBeatsHDMI(t *testing.T) {
	got := resolveAudio(Presence{HDMI: true, BluetoothAudio: true})
	if got != AudioBluetooth {
		t.Fatalf("hdmi and bluetooth attached: got %v, want bluetooth", got)
	}
}

// TestSpeakersWhenNothingIsAttached pins the fallback.
func TestSpeakersWhenNothingIsAttached(t *testing.T) {
	got := resolveAudio(Presence{})
	if got != AudioSpeakers {
		t.Fatalf("nothing attached: got %v, want speakers", got)
	}
}

// TestHDMIVideoLeavesAudioAlone pins that video and audio are separate choices:
// a TV changes where the picture goes and not what the audio endpoint is.
func TestHDMIVideoLeavesAudioAlone(t *testing.T) {
	if got := resolveVideo(Presence{HDMI: true}); got != VideoHDMI {
		t.Fatalf("hdmi attached: got video %v", got)
	}
	if got := resolveAudio(Presence{HDMI: true, Jack: true}); got != AudioHeadphones {
		t.Fatalf("hdmi with headphones: got audio %v", got)
	}
}

// TestPanelWithoutTV pins the fallback display.
func TestPanelWithoutTV(t *testing.T) {
	if got := resolveVideo(Presence{}); got != VideoPanel {
		t.Fatalf("no hdmi: got video %v", got)
	}
}

// TestPadNameChangeIsAChange pins that the loop notices a renamed node: two
// pads with the same device but a different name are not the same set.
func TestPadNameChangeIsAChange(t *testing.T) {
	before := Presence{Pads: []Pad{{Device: "/dev/input/event3", Name: "Pad A"}}}
	after := Presence{Pads: []Pad{{Device: "/dev/input/event3", Name: "Pad B"}}}
	if !changed(before, after) {
		t.Fatal("a renamed pad did not count as a change")
	}
}

// TestCardOrderIsAChange pins that the same cards in another order are a change,
// because the boot card is listed first.
func TestCardOrderIsAChange(t *testing.T) {
	a := Presence{Cards: []Card{{Root: "/"}, {Root: "/mnt/sdcard2", Data: true}}}
	b := Presence{Cards: []Card{{Root: "/mnt/sdcard2", Data: true}, {Root: "/"}}}
	if !changed(a, b) {
		t.Fatal("a reordered card set did not count as a change")
	}
}
