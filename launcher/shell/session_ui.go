package shell

import (
	"fmt"

	"github.com/jheronimus/minime/launcher/platform"
)

// pausedForTouch stops emulation around a call that touches core state (savestates must not race the emulation goroutine), then resumes unless the player had paused the game explicitly.
func (a *App) pausedForTouch(fn func() error) error {
	wasPaused := a.paused
	a.session.Pause()
	err := fn()
	if !wasPaused {
		a.session.Resume()
	}
	return err
}

// saveStateSlot serializes the running game into the active slot. Saving into an occupied slot asks for confirmation first, hosted by the pause menu.
func (a *App) saveStateSlot() {
	slot := a.session.ActiveStateSlot()
	slots := a.session.Slots()
	if slot >= 0 && slot < len(slots) && slots[slot].Exists {
		if a.menu != nil {
			a.session.Pause()
			a.menu.Open(true, a.session.Title())
			a.menu.PromptOverwriteSave(slot)
			return
		}
	}
	if err := a.pausedForTouch(func() error { return a.session.SaveStateSlot(slot) }); err != nil {
		a.osd.Show(platform.Notice{
			Title:     "Save failed",
			Subtitle:  err.Error(),
			Placement: platform.PlacementTopLeft,
		})
		return
	}
	a.osd.Show(platform.Notice{
		Icon:      platform.IconCheck,
		Title:     "State saved",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: platform.PlacementTopLeft,
	})
}

// loadStateSlot restores the most recent savestate into the running game.
func (a *App) loadStateSlot() {
	slot := a.session.NewestStateSlot()
	if slot < 0 {
		a.osd.Show(platform.Notice{
			Title:     "No save states",
			Placement: platform.PlacementTopLeft,
		})
		return
	}
	// Loading discards everything since the state was written, so the shortcut
	// asks first; the menu hosts the prompt while the game stays paused.
	if a.menu != nil {
		a.session.Pause()
		a.menu.Open(true, a.session.Title())
		a.menu.PromptLoadState(slot)
		return
	}
	if err := a.pausedForTouch(func() error { return a.session.LoadState(slot) }); err != nil {
		a.osd.Show(platform.Notice{
			Title:     "Load failed",
			Subtitle:  err.Error(),
			Placement: platform.PlacementTopLeft,
		})
		return
	}
	a.osd.Show(platform.Notice{
		Icon:      platform.IconCheck,
		Title:     "State loaded",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: platform.PlacementTopLeft,
	})
}

// cycleSaveSlot moves the shortcut save target by dir and shows the new slot.
func (a *App) cycleSaveSlot(dir int) {
	// Walk the used slots plus the next free one; with no states yet that is
	// just slot 0.
	count := len(a.session.Slots()) + 1
	slot := (a.session.ActiveStateSlot() + dir + count) % count
	a.session.SetActiveStateSlot(slot)
	a.osd.Show(platform.Notice{
		Title:     "Save slot",
		Subtitle:  fmt.Sprintf("Slot %d", slot+1),
		Placement: platform.PlacementBottomCenter,
	})
}

// togglePause freezes or resumes emulation without opening the menu.
func (a *App) togglePause() {
	a.paused = !a.paused
	if a.paused {
		a.session.Pause()
		a.osd.Show(platform.Notice{Title: "Paused", Placement: platform.PlacementBottomCenter})
		return
	}
	a.session.Resume()
	a.osd.Show(platform.Notice{Title: "Resumed", Placement: platform.PlacementBottomCenter})
}
