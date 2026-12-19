package util

import (
	"bytes"
	"fmt"
	"image"
	"os"
)

// DecodeImageFile reads and decodes the image at path.
func DecodeImageFile(path string) (image.Image, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	return img, nil
}

// DecodeFirstImage returns the first candidate path that reads and decodes, nil when none does.
func DecodeFirstImage(paths []string) image.Image {
	for _, p := range paths {
		if img, err := DecodeImageFile(p); err == nil {
			return img
		}
	}
	return nil
}

// DecodeImageBytes decodes an in-memory image.
func DecodeImageBytes(data []byte) (image.Image, error) {
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	return img, nil
}
