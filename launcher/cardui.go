package main

import (
	"fmt"
	"time"

	"github.com/hajimehoshi/ebiten/v2"
)

// cardDialog is a blocking modal hosted by the launcher chrome: the format
// question, the settings-replica questions, and the reboot prompt.
type cardDialog struct {
	title    string
	subtitle string
	actions  []string
	cursor   int
	onAnswer func(choice int)
}

// cardTick feeds the second SD slot. Card work never happens while a game
// runs: insertion, removal, mounting, formatting and the settings questions
// are all handled once the player is back in the launcher.
func (a *app) cardTick() {
	if a.cards == nil || a.session != nil || a.splash != nil {
		return
	}
	if a.cards.Probe() {
		a.browser.SetRoots(a.cards.RomDirs())
		// A card from an older build still has its states in the flat layout.
		for _, card := range a.cards.Cards() {
			migrateSavestateLayout(card.SaveDir())
		}
		a.cardPrompted = false
		a.settingsChecked = false
	}
	if a.dialog != nil {
		return
	}
	if time.Since(a.lastCardCheck) < 2*time.Second {
		return
	}
	a.lastCardCheck = time.Now()

	switch state, dev := a.cards.State(); state {
	case dataCardNeedsFormat:
		if !a.cardPrompted {
			a.raiseFormatPrompt(dev)
		}
	case dataCardMounted:
		a.checkSettingsReplica()
	}
}

// raiseFormatPrompt offers to prepare an unusable card. Formatting erases the
// card, so it always takes an explicit yes.
func (a *app) raiseFormatPrompt(dev string) {
	a.cardPrompted = true
	a.dialog = &cardDialog{
		title:    "Card in Slot 2 Is Not FAT32",
		subtitle: "Format it as a Minime data card?\nEverything on it will be erased.",
		actions:  []string{"Format", "Cancel"},
		onAnswer: func(choice int) {
			if choice != 0 {
				return
			}
			if err := a.cards.FormatPending(); err != nil {
				a.browser.SetStatus("Format failed: " + err.Error())
				return
			}
			a.browser.SetRoots(a.cards.RomDirs())
			if data, ok := a.cards.DataCard(); ok {
				a.pushSettings(a.cards.System(), data)
			}
			a.settingsChecked = true
			a.browser.SetStatus("Data card ready")
		},
	}
}

// checkSettingsReplica reconciles the boot card's live settings with the
// data card's mirror. It runs once per card change.
func (a *app) checkSettingsReplica() {
	if a.settingsChecked {
		return
	}
	data, ok := a.cards.DataCard()
	if !ok {
		return
	}
	sys := a.cards.System()
	a.settingsChecked = true

	if !isReplica(data) {
		// An empty data card receives this card's settings. A card that already
		// carries another system's settings is left alone: it may be a foreign
		// system card, and overwriting it would be destructive.
		if _, files, has := newestFileTime(data.ConfigDir()); !has || files == 0 {
			a.pushSettings(sys, data)
		}
		return
	}

	d, _ := compareSettings(sys, data)
	if !d.pull {
		a.pushSettings(sys, data)
		return
	}
	a.raiseSettingsPrompt(sys, data, d)
}

// raiseSettingsPrompt asks whether to adopt the data card's settings. Applying
// them is not reversible and only takes effect after a reboot, so the prompt
// ends with a reboot question.
func (a *app) raiseSettingsPrompt(sys, data Card, d settingsDecision) {
	title := "Settings Found on Data Card"
	if !d.fresh {
		title = "Newer Settings on Data Card"
	}
	a.cardPrompted = true
	a.dialog = &cardDialog{
		title:    title,
		subtitle: fmt.Sprintf("The data card's copy is %s.\nApply it? This is not reversible.", describeAge(d.age)),
		actions:  []string{"Apply", "Keep This Card's"},
		onAnswer: func(choice int) {
			if choice != 0 {
				return
			}
			if _, err := syncConfigTree(data.ConfigDir(), sys.ConfigDir(), sys.ConfigDir()); err != nil {
				a.browser.SetStatus("Settings: " + err.Error())
				return
			}
			_ = markSynced(sys)
			a.dialog = &cardDialog{
				title:    "Settings Applied",
				subtitle: "Reboot the device to take effect?",
				actions:  []string{"Reboot", "Later"},
				onAnswer: func(c int) {
					if c == 0 && a.platform != nil {
						a.platform.Reboot()
					}
				},
			}
		},
	}
}

// pushSettings mirrors the boot card's settings onto the data card so a
// reflash can restore them.
func (a *app) pushSettings(sys, data Card) {
	skipped, err := syncConfigTree(sys.ConfigDir(), data.ConfigDir(), sys.ConfigDir())
	if err != nil {
		a.browser.SetStatus("Settings mirror: " + err.Error())
		return
	}
	_ = markReplica(data)
	if len(skipped) > 0 {
		a.browser.SetStatus("Settings mirrored (Bluetooth pairings skipped)")
		return
	}
	_ = markSynced(sys)
}

// updateCardDialog routes input through an open card dialog.
func (a *app) updateCardDialog() {
	d := a.dialog
	if d == nil {
		return
	}
	var mask uint32
	if a.input != nil {
		mask = a.input.RawState()
	}
	pressed := a.repeater.poll(mask)
	confirm := pressed&(1<<DeviceIDJoypadA|1<<DeviceIDJoypadStart) != 0
	cancel := pressed&(1<<DeviceIDJoypadB) != 0
	if len(d.actions) > 1 && pressed&(1<<DeviceIDJoypadUp|1<<DeviceIDJoypadDown|1<<DeviceIDJoypadLeft|1<<DeviceIDJoypadRight) != 0 {
		d.cursor = 1 - d.cursor
		a.sfx.PlayNav()
	}
	if !confirm && !cancel {
		return
	}
	choice := d.cursor
	if cancel {
		choice = 1
		a.sfx.PlayBack()
	} else {
		a.sfx.PlayEnter()
	}
	a.dialog = nil
	if d.onAnswer != nil {
		d.onAnswer(choice)
	}
}

// drawCardDialog renders the open card dialog over the launcher.
func (a *app) drawCardDialog(screen *ebiten.Image) {
	d := a.dialog
	if d == nil {
		return
	}
	drawDialog(screen, DialogOptions{
		Title:    d.title,
		Subtitle: d.subtitle,
		Actions:  d.actions,
		Selected: d.cursor,
	})
}
