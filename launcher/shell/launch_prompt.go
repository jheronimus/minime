package shell

import (
	"fmt"
	"path/filepath"
	"time"

	"github.com/jheronimus/minime/launcher/game"
	"github.com/jheronimus/minime/launcher/util"
)

// launchPrompt is the resume / start-over prompt shown when launching a game
// that already has a savestate (mockup 06): a shared Dialog whose actions are
// Resume and Start Over.
type launchPrompt struct {
	game game.Game // carrying the resolved ROM and core
	slot int       // savestate slot Resume restores
	dlg  MenuList
}

// newLaunchPrompt returns nil when the game has no savestates to offer.
func newLaunchPrompt(g game.Game) *launchPrompt {
	// Savestates stay keyed by the ROM-derived title; only the label the prompt
	// shows uses the clean game name.
	storageTitle := game.GameTitle(g.ROM)
	label := g.Title
	if label == "" {
		label = game.ParseBaseTitle(filepath.Base(g.ROM))
	}
	g.Saves = game.FindSavestates(g.SaveDir(), storageTitle)
	newest := g.NewestSave()
	if newest == nil {
		return nil
	}
	return &launchPrompt{
		game: g,
		slot: newest.Slot,
		dlg: NewDialog(label,
			fmt.Sprintf("Saved %s ago · Slot %d", util.DescribeAge(time.Since(newest.ModTime)), newest.Slot+1),
			"Resume", "Start over"),
	}
}
