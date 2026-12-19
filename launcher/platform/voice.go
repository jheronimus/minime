package platform

// Voice is the launcher talking to the hardware: an HDMI switch, the internal
// panel, an audio sink, the pads and the cards.
//
// A method is called only when the value it carries changed; the first call
// carries the initial state.
type Voice interface {
	SetVideo(VideoRoute) error
	SetAudio(AudioRoute) error
	SetPads([]Pad) error
	SetCards([]Card) error
}

// DryRun reports instead of acting, so detection can be checked on a device
// before anything is allowed to touch the panel.
type DryRun struct{}

func (DryRun) SetVideo(r VideoRoute) error { println("video:", r.String()); return nil }

func (DryRun) SetAudio(r AudioRoute) error { println("audio:", r.String()); return nil }

func (DryRun) SetPads(pads []Pad) error {
	for _, p := range pads {
		println("pad:", p.Device, p.Name)
	}
	return nil
}

func (DryRun) SetCards(cards []Card) error {
	for _, c := range cards {
		println("card:", c.Root, c.Device)
	}
	return nil
}
