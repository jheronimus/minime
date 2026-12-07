package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
)

type ScrapeStatus string

const (
	ScrapeStatusPending   ScrapeStatus = "pending"
	ScrapeStatusScraped   ScrapeStatus = "scraped"
	ScrapeStatusUnmatched ScrapeStatus = "unmatched"
)

// LibraryGame is the persistent browser state for one title on one card.
type LibraryGame struct {
	System       string       `json:"system"`
	Title        string       `json:"title"`
	Version      string       `json:"version,omitempty"`
	ScrapeStatus ScrapeStatus `json:"scrape_status"`
}

type libraryFile struct {
	Games []LibraryGame `json:"games"`
}

type libraryCard struct {
	games map[string]LibraryGame
	raw   []byte
}

// GameLibrary stores one library.json alongside each card's ROM folders.
type GameLibrary struct {
	mu    sync.RWMutex
	cards map[string]*libraryCard
}

func NewGameLibrary() *GameLibrary {
	return &GameLibrary{cards: make(map[string]*libraryCard)}
}

func libraryPath(romsDir string) string {
	return filepath.Join(romsDir, "library.json")
}

func libraryGameKey(system, title string) string {
	return system + "\x00" + strings.ToLower(title)
}

// Reconcile makes each card's library contain exactly the games currently
// found on that card, preserving chosen versions and scrape status.
func (l *GameLibrary) Reconcile(romsDirs []string, games []GameEntry) error {
	l.mu.Lock()
	defer l.mu.Unlock()

	byRoot := make(map[string][]GameEntry, len(romsDirs))
	for _, root := range romsDirs {
		root = filepath.Clean(root)
		byRoot[root] = nil
	}
	for _, game := range games {
		root := filepath.Clean(game.RomsDir())
		byRoot[root] = append(byRoot[root], game)
	}

	for root, entries := range byRoot {
		card, err := l.cardLocked(root)
		if err != nil {
			return err
		}
		current := make(map[string]LibraryGame, len(entries))
		for _, game := range entries {
			key := libraryGameKey(game.System, game.Title)
			record, ok := card.games[key]
			if !ok {
				record = LibraryGame{ScrapeStatus: ScrapeStatusPending}
			}
			record.System = game.System
			record.Title = game.Title
			if record.ScrapeStatus == "" {
				record.ScrapeStatus = ScrapeStatusPending
			}
			if record.Version != "" && !slices.ContainsFunc(game.Versions, func(version GameVersion) bool {
				return version.RelPath == record.Version
			}) {
				record.Version = ""
			}
			current[key] = record
		}
		card.games = current
		if err := l.writeCardLocked(root, card); err != nil {
			return err
		}
	}
	return nil
}

// Record returns a game's persisted state. Missing records are pending.
func (l *GameLibrary) Record(romsDir, system, title string) LibraryGame {
	l.mu.RLock()
	defer l.mu.RUnlock()
	if card := l.cards[filepath.Clean(romsDir)]; card != nil {
		if record, ok := card.games[libraryGameKey(system, title)]; ok {
			return record
		}
	}
	return LibraryGame{System: system, Title: title, ScrapeStatus: ScrapeStatusPending}
}

// SetVersion remembers the ROM path selected for a game, relative to its
// system directory.
func (l *GameLibrary) SetVersion(romsDir, system, title, version string) error {
	return l.update(romsDir, system, title, func(record *LibraryGame) {
		record.Version = version
	})
}

// SetScrapeStatus persists the latest scraper result for a game.
func (l *GameLibrary) SetScrapeStatus(romsDir, system, title string, status ScrapeStatus) error {
	switch status {
	case ScrapeStatusPending, ScrapeStatusScraped, ScrapeStatusUnmatched:
	default:
		return fmt.Errorf("invalid scrape status %q", status)
	}
	return l.update(romsDir, system, title, func(record *LibraryGame) {
		record.ScrapeStatus = status
	})
}

func (l *GameLibrary) update(romsDir, system, title string, update func(*LibraryGame)) error {
	root := filepath.Clean(romsDir)
	l.mu.Lock()
	defer l.mu.Unlock()

	card, err := l.cardLocked(root)
	if err != nil {
		return err
	}
	key := libraryGameKey(system, title)
	record, ok := card.games[key]
	if !ok {
		record = LibraryGame{
			System:       system,
			Title:        title,
			ScrapeStatus: ScrapeStatusPending,
		}
	}
	update(&record)
	card.games[key] = record
	return l.writeCardLocked(root, card)
}

func (l *GameLibrary) cardLocked(romsDir string) (*libraryCard, error) {
	if l.cards == nil {
		l.cards = make(map[string]*libraryCard)
	}
	if card := l.cards[romsDir]; card != nil {
		return card, nil
	}

	card := &libraryCard{games: make(map[string]LibraryGame)}
	raw, err := os.ReadFile(libraryPath(romsDir))
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("read game library %s: %w", libraryPath(romsDir), err)
	}
	if err == nil {
		var file libraryFile
		if err := json.Unmarshal(raw, &file); err != nil {
			return nil, fmt.Errorf("decode game library %s: %w", libraryPath(romsDir), err)
		}
		for _, game := range file.Games {
			card.games[libraryGameKey(game.System, game.Title)] = game
		}
		card.raw = raw
	}
	l.cards[romsDir] = card
	return card, nil
}

func (l *GameLibrary) writeCardLocked(romsDir string, card *libraryCard) error {
	games := make([]LibraryGame, 0, len(card.games))
	for _, game := range card.games {
		games = append(games, game)
	}
	slices.SortFunc(games, func(a, b LibraryGame) int {
		if c := strings.Compare(a.System, b.System); c != 0 {
			return c
		}
		if c := strings.Compare(strings.ToLower(a.Title), strings.ToLower(b.Title)); c != 0 {
			return c
		}
		return strings.Compare(a.Title, b.Title)
	})

	data, err := json.MarshalIndent(libraryFile{Games: games}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode game library: %w", err)
	}
	data = append(data, '\n')
	if bytes.Equal(data, card.raw) {
		return nil
	}
	if err := os.MkdirAll(romsDir, 0755); err != nil {
		return fmt.Errorf("create ROM directory %s: %w", romsDir, err)
	}
	path := libraryPath(romsDir)
	if err := writeFileAtomic(path, data, 0644); err != nil {
		return fmt.Errorf("write game library %s: %w", path, err)
	}
	card.raw = data
	return nil
}
