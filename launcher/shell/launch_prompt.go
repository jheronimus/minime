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
	req  *game.LaunchRequest
	slot int // savestate slot Resume restores
	dlg  Dialog
}

// newLaunchPrompt returns nil when the game has no savestates to offer.
func newLaunchPrompt(req *game.LaunchRequest, saveDir string) *launchPrompt {
	// Savestates stay keyed by the ROM-derived title; only the label the prompt
	// shows uses the clean game name.
	storageTitle := game.GameTitle(req.ROMPath)
	label := req.Title
	if label == "" {
		label = game.ParseBaseTitle(filepath.Base(req.ROMPath))
	}
	slots := game.FindSavestates(saveDir, storageTitle)
	newest := game.NewestSavestate(slots)
	if newest == nil {
		return nil
	}
	return &launchPrompt{
		req:  req,
		slot: newest.Slot,
		dlg: NewDialog(label,
			fmt.Sprintf("Saved %s ago · Slot %d", util.DescribeAge(time.Since(newest.ModTime)), newest.Slot+1),
			"Resume", "Start over"),
	}
}
