package logger

import (
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
)

// StartPprof serves runtime/pprof when MINIME_PPROF is set, so CPU, heap and
// goroutine profiles are one curl away over SSH or the LAN. It listens on all
// interfaces by default: these devices run with lo down, so 127.0.0.1 does
// not exist; MINIME_PPROF_ADDR narrows it where loopback does. It is a debug
// endpoint rather than a log line: the monitor covers the cheap always-on
// view, pprof answers which functions the time actually went to.
func StartPprof() {
	if os.Getenv("MINIME_PPROF") == "" {
		return
	}
	addr := os.Getenv("MINIME_PPROF_ADDR")
	if addr == "" {
		addr = ":6060"
	}
	go func() {
		if err := http.ListenAndServe(addr, nil); err != nil {
			fmt.Fprintf(os.Stderr, "pprof: %v\n", err)
		}
	}()
}
