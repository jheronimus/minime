package platform

// Routes is what the loop resolved from one pass over the endpoints.
type Routes struct {
	Video VideoRoute
	Audio AudioRoute
	Pads  []Pad
	Cards []Card
}

type VideoRoute uint8

const (
	VideoPanel VideoRoute = iota
	VideoHDMI
)

func (r VideoRoute) String() string {
	if r == VideoHDMI {
		return "hdmi"
	}
	return "panel"
}

type AudioRoute uint8

const (
	AudioSpeakers AudioRoute = iota
	AudioHeadphones
	AudioBluetooth
	AudioHDMI
)

func (r AudioRoute) String() string {
	switch r {
	case AudioHeadphones:
		return "headphones"
	case AudioBluetooth:
		return "bluetooth"
	case AudioHDMI:
		return "hdmi"
	}
	return "speakers"
}

func resolve(p Presence) Routes {
	return Routes{
		Video: resolveVideo(p),
		Audio: resolveAudio(p),
		Pads:  p.Pads,
		Cards: p.Cards,
	}
}

func resolveVideo(p Presence) VideoRoute {
	if p.HDMI {
		return VideoHDMI
	}
	return VideoPanel
}

func resolveAudio(p Presence) AudioRoute {
	switch {
	case p.Jack:
		return AudioHeadphones
	case p.BluetoothAudio:
		return AudioBluetooth
	case p.HDMI:
		return AudioHDMI
	default:
		return AudioSpeakers
	}
}
