package game

import (
	"archive/zip"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// maxContentSize bounds an extracted ROM. A cartridge image is a few megabytes;
// a larger member is either a disc image this core cannot run or a bad archive,
// and reading it into memory would cost the launcher its frame budget.
const maxContentSize = 64 << 20

// resolveContent returns a path the core can open itself.
//
// A core reads one file, while a card commonly stores a cartridge as a single
// archive member. An archive is unpacked next to the card's temporary area and
// the extracted file is returned with the directory to remove later; anything
// the core names as its own extension is handed over untouched.
func resolveContent(extension, path string) (string, string, error) {
	if extension == "" || strings.EqualFold(filepath.Ext(path), "."+extension) {
		return path, "", nil
	}
	if !strings.EqualFold(filepath.Ext(path), ".zip") {
		return "", "", fmt.Errorf("core does not take %s", filepath.Base(path))
	}
	return extractZip(path)
}

// extractZip unpacks the first member that is not metadata or a subdirectory.
// A card carries .info and ._ files beside its ROMs, and neither is the game.
func extractZip(path string) (string, string, error) {
	r, err := zip.OpenReader(path)
	if err != nil {
		return "", "", fmt.Errorf("open %s: %w", filepath.Base(path), err)
	}
	defer func() { _ = r.Close() }()

	dir, err := os.MkdirTemp("", "minime-rom-")
	if err != nil {
		return "", "", fmt.Errorf("extract %s: %w", filepath.Base(path), err)
	}

	for _, f := range r.File {
		name := filepath.Base(f.Name)
		if f.FileInfo().IsDir() || strings.HasPrefix(name, ".") {
			continue
		}
		if f.UncompressedSize64 > maxContentSize {
			continue
		}
		if err := copyMember(dir, name, f); err != nil {
			removeTemp(dir)
			return "", "", err
		}
		return filepath.Join(dir, name), dir, nil
	}

	removeTemp(dir)
	return "", "", fmt.Errorf("no ROM in %s", filepath.Base(path))
}

// copyMember writes one archive member into dir.
func copyMember(dir, name string, f *zip.File) error {
	src, err := f.Open()
	if err != nil {
		return fmt.Errorf("read %s: %w", name, err)
	}
	defer func() { _ = src.Close() }()

	dst, err := os.Create(filepath.Join(dir, name))
	if err != nil {
		return fmt.Errorf("create %s: %w", name, err)
	}
	if _, err := io.Copy(dst, src); err != nil {
		_ = dst.Close()
		return fmt.Errorf("extract %s: %w", name, err)
	}
	if err := dst.Close(); err != nil {
		return fmt.Errorf("extract %s: %w", name, err)
	}
	return nil
}

// removeTemp drops an extraction directory, if there is one.
func removeTemp(dir string) {
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}
