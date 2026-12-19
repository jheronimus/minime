package platform

// resolveVideo is a boot-time answer: Ebiten's GBM backend has no runtime output
// switch, so a change here means re-exec, not a redraw.
func resolveVideo(p *Platform) Route {
	if p.HDMI {
		return VideoHDMI
	}
	return VideoPanel
}
