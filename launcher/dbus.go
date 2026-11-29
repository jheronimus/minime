// dbus.go holds the D-Bus plumbing shared by the iwd and BlueZ backends:
// the stop channel, join group, and the property/object-manager signal loop.
package main

import (
	"sync"

	"github.com/godbus/dbus/v5"
)

// dbusLoop carries the signal-loop lifecycle both backends share.
type dbusLoop struct {
	stopCh    chan struct{}
	closeOnce sync.Once
	sigCh     chan *dbus.Signal
	wg        sync.WaitGroup
}

func newDBusLoop() dbusLoop {
	return dbusLoop{
		stopCh: make(chan struct{}),
		sigCh:  make(chan *dbus.Signal, 32),
	}
}

// run dispatches each signal to refresh until the loop is stopped or the
// connection closes.
func (d *dbusLoop) run(refresh func()) {
	for {
		select {
		case <-d.stopCh:
			return
		case sig, ok := <-d.sigCh:
			if !ok {
				return
			}
			if sig == nil {
				continue
			}
			refresh()
		}
	}
}

// stop closes the loop once and waits for it and the worker group to exit.
func (d *dbusLoop) stop() {
	d.closeOnce.Do(func() { close(d.stopCh) })
	d.wg.Wait()
}
