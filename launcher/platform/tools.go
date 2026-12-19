package platform

import (
	"os/exec"
	"strconv"
)

// amixer runs one amixer query on the named card and returns its stdout.
//
// The card is named explicitly on purpose: the default control device is the
// sound server's own ctl card, which exposes only a virtual Master and hides
// every hardware switch.
func amixer(card int, args ...string) (string, error) {
	argv := make([]string, 0, 2+len(args))
	argv = append(argv, "-c", strconv.Itoa(card))
	argv = append(argv, args...)
	out, err := exec.Command("amixer", argv...).Output()
	return string(out), err
}
