package platform

type VideoRoute uint8

const (
	VideoPanel VideoRoute = iota
	VideoHDMI
)

type AudioRoute uint8

const (
	AudioSpeakers AudioRoute = iota
	AudioHeadphones
	AudioBluetooth
	AudioHDMI
)

func (r VideoRoute) String() string {
	if r == VideoHDMI {
		return "hdmi"
	}
	return "panel"
}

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
