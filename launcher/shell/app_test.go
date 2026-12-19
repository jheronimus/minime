// app_test.go covers the launcher's frame-present decision: the status tray
// forces a buffer swap only when the content it renders actually moved.
package shell

import (
	"testing"

	"github.com/jheronimus/minime/launcher/platformtest"
)

// TestChromeDrivesPresentOnChange pins the rule that replaced the domains'
// publish counters: the tray is compared against what is on screen, so only a
// real change asks for a presented frame.
func TestChromeDrivesPresentOnChange(t *testing.T) {
	wifi := platformtest.NewWiFi()
	a := &App{wifi: wifi}

	a.chrome = a.chromeStatus()
	// Nothing is on screen yet, so the first painted tray differs.
	if a.chrome == a.chromeShown {
		t.Fatal("a fresh app should report the tray as changed")
	}

	a.chromeShown = a.chrome
	a.chrome = a.chromeStatus()
	if a.chrome != a.chromeShown {
		t.Fatal("an unchanged tray must not ask for a frame")
	}

	// A Wi-Fi state change reaches the tray without any domain publishing a
	// counter: the app reads what the domain already exposes. The stub seeds a
	// connection, so dropping it is the change.
	if !a.chrome.WiFi {
		t.Fatal("tray should start with the stub's seeded connection")
	}
	wifi.DropConnection()

	a.chrome = a.chromeStatus()
	if a.chrome == a.chromeShown {
		t.Fatal("a dropped connection should change the tray")
	}
	if a.chrome.WiFi {
		t.Fatal("tray should show Wi-Fi as disconnected")
	}
}
