package platform

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
)

// probeJack reads the ALSA jack control, the only source that needs no listener.
// A codec without one reports false and keeps the speakers audible.
func probeJack() bool {
	card, _ := soundCards()
	if card < 0 {
		return false
	}
	out, err := amixer(card, "contents")
	if err != nil {
		return false
	}
	for block := range strings.SplitSeq(out, "numid=") {
		low := strings.ToLower(block)
		if !strings.Contains(low, "jack") {
			continue
		}
		if !strings.Contains(low, "headphone") && !strings.Contains(low, "hp") {
			continue
		}
		if strings.Contains(low, "values=on") {
			return true
		}
		if strings.Contains(low, "values=off") {
			return false
		}
	}
	return false
}

// soundCards returns the codec card index and the HDMI card index, or -1 when a
// card is absent.
func soundCards() (codec, hdmi int) {
	codec, hdmi = -1, -1
	data, err := os.ReadFile("/proc/asound/cards")
	if err != nil {
		return -1, -1
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] < '0' || line[0] > '9' {
			continue
		}
		idx, _, ok := strings.Cut(line, " ")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(idx)
		if err != nil {
			continue
		}
		if strings.Contains(strings.ToLower(line), "hdmi") {
			if hdmi < 0 {
				hdmi = n
			}
			continue
		}
		if codec < 0 {
			codec = n
		}
	}
	return codec, hdmi
}

// amixer names the card explicitly: the default control device is the sound
// server's own ctl card, which hides every hardware switch.
func amixer(card int, args ...string) (string, error) {
	argv := make([]string, 0, 2+len(args))
	argv = append(argv, "-c", strconv.Itoa(card))
	argv = append(argv, args...)
	out, err := exec.Command("amixer", argv...).Output()
	return string(out), err
}
