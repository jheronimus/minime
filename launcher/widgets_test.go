package main

import (
	"testing"
	"time"
)

func TestOSDVisibility(t *testing.T) {
	now := time.Unix(0, 0)
	o := osd{now: func() time.Time { return now }}

	// The zero value renders nothing.
	if o.visible() {
		t.Fatal("zero-value osd visible")
	}

	// show opens a visibility window; it closes after osdVisibleFor.
	o.show(NoticeOptions{Title: "Volume", Value: 50, Max: 100})
	if !o.visible() {
		t.Fatal("osd not visible after show")
	}
	now = now.Add(osdVisibleFor)
	if o.visible() {
		t.Fatal("osd still visible past the window")
	}

	// Showing again after expiry reopens the window.
	o.show(NoticeOptions{Title: "Brightness", Value: 7, Max: 10})
	if !o.visible() {
		t.Fatal("osd not visible after re-show")
	}
	if o.opts.Title != "Brightness" || o.opts.Value != 7 || o.opts.Max != 10 {
		t.Fatalf("osd fields = %q %d/%d", o.opts.Title, o.opts.Value, o.opts.Max)
	}

	// An explicit duration overrides the default window.
	o.show(NoticeOptions{Title: "State Saved", Duration: 3 * time.Second})
	now = now.Add(2 * time.Second)
	if !o.visible() {
		t.Fatal("osd expired before the explicit duration")
	}
	now = now.Add(time.Second)
	if o.visible() {
		t.Fatal("osd still visible past the explicit duration")
	}
}
