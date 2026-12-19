package game

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"
)

// TestResolveContentPassesANativeROMThrough pins the common case: a core that
// declares .gb gets the .gb file untouched and nothing to clean up.
func TestResolveContentPassesANativeROMThrough(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tetris.gb")
	got, dir, err := resolveContent("gb", path)
	if err != nil {
		t.Fatal(err)
	}
	if got != path || dir != "" {
		t.Fatalf("got %q and temp %q, want the path unchanged and no temp", got, dir)
	}
}

// TestResolveContentRefusesAnUnknownSuffix pins that content a core does not
// declare and cannot be unpacked is not handed over to be guessed at.
func TestResolveContentRefusesAnUnknownSuffix(t *testing.T) {
	path := filepath.Join(t.TempDir(), "box.png")
	if _, _, err := resolveContent("gb", path); err == nil {
		t.Fatal("a core that takes .gb was handed a .png")
	}
}

// TestResolveContentUnpacksAZipROM pins the card layout the device actually
// uses: the cartridge is a single .zip, and the core gets a plain file.
func TestResolveContentUnpacksAZipROM(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "Tetris (World).zip")
	writeZip(t, archive, map[string][]byte{
		"._Tetris (World).gb": {0x00, 0x05, 0x16, 0x07}, // AppleDouble metadata
		"Tetris (World).gb":   []byte("cartridge"),
	})

	got, temp, err := resolveContent("gb", archive)
	if err != nil {
		t.Fatal(err)
	}
	defer removeTemp(temp)

	if filepath.Base(got) != "Tetris (World).gb" {
		t.Fatalf("extracted %q, want the game and not its metadata", filepath.Base(got))
	}
	data, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != "cartridge" {
		t.Fatalf("extracted %q", data)
	}
}

// TestResolveContentRejectsAnEmptyZip pins the error path, so a broken archive
// is a launch failure with a reason instead of a core reading nothing.
func TestResolveContentRejectsAnEmptyZip(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "empty.zip")
	writeZip(t, archive, map[string][]byte{".info/": {}})
	if _, _, err := resolveContent("gb", archive); err == nil {
		t.Fatal("an archive with no game produced a path")
	}
}

func writeZip(t *testing.T, path string, files map[string][]byte) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()

	w := zip.NewWriter(f)
	for name, body := range files {
		entry, err := w.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := entry.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
}
