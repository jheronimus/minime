//go:build !linux

package main

func runPreEbitenSplash(_ bool, _ *SoundEffects, _ string, bgInit func()) bool {
	if bgInit != nil {
		bgInit()
	}
	return false
}
