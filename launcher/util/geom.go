package util

// ImageFit selects how an image fills its box.
type ImageFit uint8

const (
	FitCover ImageFit = iota
	FitContain
	FitStretch
)

// FitRect returns the uniform scale and centered top-left offset that place a
// srcW×srcH image in an availW×availH box: FitContain letterboxes, FitCover
// crops the overflow.
func FitRect(srcW, srcH, availW, availH int, fit ImageFit) (scale float64, x, y int) {
	w, h := float64(availW)/float64(srcW), float64(availH)/float64(srcH)
	scale = min(w, h)
	if fit == FitCover {
		scale = max(w, h)
	}
	return scale, (availW - int(float64(srcW)*scale)) / 2, (availH - int(float64(srcH)*scale)) / 2
}
