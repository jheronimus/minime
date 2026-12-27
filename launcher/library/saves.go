package library

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// GameSaveDir is the folder holding one game's savestates. Keeping them apart rather than side by side in saves/ keeps games (and different versions of one game) from ever picking up each other's states.
func GameSaveDir(saveDir, title string) string {
	return filepath.Join(saveDir, title)
}

// StatePath is the savestate file for one slot.
func StatePath(saveDir, title string, slot int) string {
	return filepath.Join(GameSaveDir(saveDir, title), fmt.Sprintf("st%d", slot))
}

// ThumbnailPath is the savestate thumbnail for one slot.
func ThumbnailPath(saveDir, title string, slot int) string {
	return filepath.Join(GameSaveDir(saveDir, title), fmt.Sprintf("st%d.png", slot))
}

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// FindSavestates scans the game's save folder for its savestates, lowest slot
// first. Only occupied slots are returned, so a save's position carries no
// meaning and a hole left by a delete is a gap in the list. Files are matched
// by their exact "st<N>" name rather than globbed: titles routinely contain
// glob metacharacters, and a half-written "st2.tmp" must not count.
func FindSavestates(saveDir, title string) []Save {
	entries, err := os.ReadDir(GameSaveDir(saveDir, title))
	if err != nil {
		return nil
	}
	type found struct {
		thumb   bool
		modTime time.Time
	}
	bySlot := make(map[int]found)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		isThumb := strings.HasSuffix(name, ".png")
		num := strings.TrimSuffix(name, ".png")
		if !strings.HasPrefix(num, "st") {
			continue
		}
		num = num[len("st"):]
		if !allDigits(num) {
			continue
		}
		slot, err := strconv.Atoi(num)
		if err != nil {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		entry := bySlot[slot]
		if isThumb {
			entry.thumb = true
		} else {
			entry.modTime = info.ModTime()
		}
		bySlot[slot] = entry
	}
	saves := make([]Save, 0, len(bySlot))
	for slot, entry := range bySlot {
		save := Save{Slot: slot, ModTime: entry.modTime}
		if entry.thumb {
			save.Thumbnail = ThumbnailPath(saveDir, title, slot)
		}
		saves = append(saves, save)
	}
	slices.SortFunc(saves, func(a, b Save) int { return a.Slot - b.Slot })
	return saves
}

// NextEmptySlot returns the first slot after the given one that no save
// occupies, extending the unlimited slot list by one when the tail is full.
// 'after' may be -1 for "before the first slot".
func NextEmptySlot(saves []Save, after int) int {
	next := max(after+1, 0)
	for _, save := range saves {
		if save.Slot == next {
			next++
		}
	}
	return next
}

// PreviousSlot picks the slot to show after deleting one: the nearest lower
// slot still present, else the newest survivor, or -1 when none are left.
func PreviousSlot(saves []Save, deleted int) int {
	prev := -1
	for _, save := range saves {
		if save.Slot < deleted && save.Slot > prev {
			prev = save.Slot
		}
	}
	if prev >= 0 {
		return prev
	}
	var newest *Save
	for i := range saves {
		if newest == nil || saves[i].ModTime.After(newest.ModTime) {
			newest = &saves[i]
		}
	}
	if newest == nil {
		return -1
	}
	return newest.Slot
}

// NewestSave returns the most recently written save, nil when there are none.
func NewestSave(saves []Save) *Save {
	var newest *Save
	for i := range saves {
		if newest == nil || saves[i].ModTime.After(newest.ModTime) {
			newest = &saves[i]
		}
	}
	return newest
}

// savestateThumbnailCandidates lists available game-version thumbnails, newest first, so cards can fall back past black or unreadable captures.
func savestateThumbnailCandidates(g Game) []string {
	type candidate struct {
		path    string
		modTime time.Time
	}
	var candidates []candidate
	seen := make(map[string]bool)
	for _, version := range g.Versions {
		if version.Path == "" {
			continue
		}
		for _, save := range FindSavestates(g.SaveDir(), GameTitle(version.Path)) {
			if save.Thumbnail == "" || seen[save.Thumbnail] {
				continue
			}
			seen[save.Thumbnail] = true
			candidates = append(candidates, candidate{path: save.Thumbnail, modTime: save.ModTime})
		}
	}
	slices.SortFunc(candidates, func(a, b candidate) int {
		if c := b.modTime.Compare(a.modTime); c != 0 {
			return c
		}
		return strings.Compare(a.path, b.path)
	})
	paths := make([]string, len(candidates))
	for i, candidate := range candidates {
		paths[i] = candidate.path
	}
	return paths
}

// GameTitle derives the display and savestate-storage title from a ROM path.
func GameTitle(romPath string) string {
	return strings.TrimSuffix(filepath.Base(romPath), filepath.Ext(romPath))
}
