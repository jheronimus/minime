// Package platformtest provides in-memory Wi-Fi and Bluetooth backends for
// tests, so menu, scraper and link tests never need a D-Bus daemon.
package platformtest

import (
	"errors"
	"slices"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/jheronimus/minime/launcher/platform"
)

type WiFi struct {
	mu    sync.RWMutex
	state platform.WiFiState
}

func NewWiFi() *WiFi {
	s := &WiFi{
		state: platform.WiFiState{
			Available: true,
			Powered:   true,
		},
	}
	s.seedNetworks()
	return s
}

func (s *WiFi) seedNetworks() {
	s.state.Networks = []platform.WiFiNetwork{
		{Path: "/net/1", SSID: "Home-5G", Type: "psk", Signal: -4500, Connected: true, Known: true},
		{Path: "/net/2", SSID: "CoffeeShop", Type: "open", Signal: -6200},
		{Path: "/net/3", SSID: "GuestNet", Type: "psk", Signal: -7400},
	}
	s.state.ConnectedSSID = "Home-5G"
}

func (s *WiFi) State() platform.WiFiState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.state
	out.Networks = slices.Clone(s.state.Networks)
	return out
}

func (s *WiFi) SetPowered(on bool) error {
	s.mu.Lock()
	s.state.Powered = on
	if !on {
		s.state.ConnectedSSID = ""
		s.state.Networks = nil
	} else if len(s.state.Networks) == 0 {
		s.seedNetworks()
	}
	s.mu.Unlock()
	return nil
}

func (s *WiFi) Scan() error { return nil }

// ScanAsync is a no-op: the stub has no background scanning.
func (s *WiFi) ScanAsync() {}

// SetPoweredAsync applies synchronously so tests stay deterministic.
func (s *WiFi) SetPoweredAsync(on bool) { _ = s.SetPowered(on) }

func (s *WiFi) PrewarmScan() {}

func (s *WiFi) Connect(net platform.WiFiNetwork, passphrase string) error {
	if net.Type != "open" && !net.Known && passphrase == "" {
		return platform.ErrPassphraseRequired
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Networks {
		if s.state.Networks[i].Path == net.Path {
			s.state.Networks[i].Connected = true
			s.state.Networks[i].Known = true
			s.state.ConnectedSSID = net.SSID
		} else {
			s.state.Networks[i].Connected = false
		}
	}
	return nil
}

func (s *WiFi) DropNetwork(path dbus.ObjectPath) {
	s.mu.Lock()
	s.state.Networks = slices.DeleteFunc(s.state.Networks, func(n platform.WiFiNetwork) bool {
		return n.Path == path
	})
	s.mu.Unlock()
}

func (s *WiFi) ForgetNetwork(path dbus.ObjectPath) error {
	s.mu.Lock()
	for i := range s.state.Networks {
		if s.state.Networks[i].Path == path {
			s.state.Networks[i].Known = false
			if s.state.Networks[i].Connected {
				s.state.Networks[i].Connected = false
				s.state.ConnectedSSID = ""
			}
		}
	}
	s.mu.Unlock()
	return nil
}

func (s *WiFi) Close() error { return nil }

type Bluetooth struct {
	mu    sync.RWMutex
	state platform.BluetoothState
}

func NewBluetooth() *Bluetooth {
	s := &Bluetooth{
		state: platform.BluetoothState{
			Available: true,
			Powered:   true,
		},
	}
	s.seedDevices()
	return s
}

func (s *Bluetooth) seedDevices() {
	s.state.Devices = []platform.BluetoothDevice{
		{Path: "/bt/1", Address: "AA:BB:CC:11:22:33", Name: "8BitDo Pro 2", Kind: platform.BTKindGamepad, Paired: true, Connected: true},
		{Path: "/bt/2", Address: "AA:BB:CC:44:55:66", Name: "AirPods Pro", Kind: platform.BTKindAudio, Paired: true},
		{Path: "/bt/3", Address: "AA:BB:CC:77:88:99", Name: "Sony WH-1000XM5", Kind: platform.BTKindAudio},
	}
}

func (s *Bluetooth) State() platform.BluetoothState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.state
	out.Devices = slices.Clone(s.state.Devices)
	return out
}

func (s *Bluetooth) SetPowered(on bool) error {
	s.mu.Lock()
	s.state.Powered = on
	if !on {
		s.state.Discovering = false
		for i := range s.state.Devices {
			s.state.Devices[i].Connected = false
		}
	} else if len(s.state.Devices) == 0 {
		s.seedDevices()
	}
	s.mu.Unlock()
	return nil
}

func (s *Bluetooth) StartDiscovery() error {
	s.mu.Lock()
	if s.state.Powered {
		s.state.Discovering = true
	}
	s.mu.Unlock()
	return nil
}

func (s *Bluetooth) StopDiscovery() error {
	s.mu.Lock()
	s.state.Discovering = false
	s.mu.Unlock()
	return nil
}

// StartDiscoveryAsync is a no-op: the stub has no background discovery.
func (s *Bluetooth) StartDiscoveryAsync() {}

// StopDiscoveryAsync is a no-op: the stub has no background discovery.
func (s *Bluetooth) StopDiscoveryAsync() {}

// SetPoweredAsync applies synchronously so tests stay deterministic.
func (s *Bluetooth) SetPoweredAsync(on bool) { _ = s.SetPowered(on) }

func (s *Bluetooth) Connect(path dbus.ObjectPath) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Devices {
		if s.state.Devices[i].Path == path {
			s.state.Devices[i].Paired = true
			s.state.Devices[i].Connected = true
			return nil
		}
	}
	return errors.New("device not found")
}

func (s *Bluetooth) Disconnect(path dbus.ObjectPath) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.state.Devices {
		if s.state.Devices[i].Path == path {
			s.state.Devices[i].Connected = false
			return nil
		}
	}
	return nil
}

func (s *Bluetooth) DropDevice(path dbus.ObjectPath) {
	s.mu.Lock()
	s.state.Devices = slices.DeleteFunc(s.state.Devices, func(d platform.BluetoothDevice) bool {
		return d.Path == path
	})
	s.mu.Unlock()
}

func (s *Bluetooth) Unpair(path dbus.ObjectPath) error {
	s.DropDevice(path)
	return nil
}

func (s *Bluetooth) Close() error { return nil }

// DropConnection clears the stub's connected SSID and marks every network
// disconnected, simulating the user roaming away from the AP.
func (s *WiFi) DropConnection() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.ConnectedSSID = ""
	for i := range s.state.Networks {
		s.state.Networks[i].Connected = false
	}
}
