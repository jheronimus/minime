package platform

// ScalingMode selects how a core frame is sized on the panel. The values are
// the persisted strings in EffectsConfig.Scaling; "" is aspect-correct.
type ScalingMode string

const (
	ScalingAspect  ScalingMode = ""
	ScalingNative  ScalingMode = "native"
	ScalingStretch ScalingMode = "stretch"
)

// ScreenEffect overlays a simulated LCD grid or CRT scanlines. The values are
// the persisted strings in EffectsConfig.Effect; "" is off.
type ScreenEffect string

const (
	EffectNone      ScreenEffect = ""
	EffectGrid      ScreenEffect = "grid"
	EffectScanlines ScreenEffect = "scanlines"
)

// EffectsConfig is the persisted Effects page state.
type EffectsConfig struct {
	Scaling ScalingMode  `json:"scaling,omitempty"` // "" aspect, "native", "stretch"
	Scale   int          `json:"scale,omitempty"`   // 0 = auto, else forced integer factor
	Effect  ScreenEffect `json:"effect,omitempty"`  // "", "grid", "scanlines"
	Filter  string       `json:"filter,omitempty"`  // "" sharp, "soft", "smooth", "crisp"
	Bezel   *bool        `json:"bezel,omitempty"`   // nil = off
}
