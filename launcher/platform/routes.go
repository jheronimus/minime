package platform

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

func (s State) Video() VideoRoute {
	if s.HDMI {
		return VideoHDMI
	}
	return VideoPanel
}

func (s State) Audio() AudioRoute {
	switch {
	case s.Jack:
		return AudioHeadphones
	case s.BluetoothAudio:
		return AudioBluetooth
	case s.HDMI:
		return AudioHDMI
	default:
		return AudioSpeakers
	}
}
