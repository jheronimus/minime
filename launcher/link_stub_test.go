package main

import (
	"errors"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/godbus/dbus/v5"
)

// Test stubs for the link backends: deterministic in-memory Wi-Fi and
// Bluetooth state so menu, scraper and link tests never need a D-Bus daemon.

type stubWiFi struct {
	mu      sync.RWMutex
	state   WiFiState
	version atomic.Uint64
}

func newStubWiFi() *stubWiFi {
	s := &stubWiFi{
		state: WiFiState{
			Available: true,
			Powered:   true,
		},
	}
	s.seedNetworks()
	return s
}

func (s *stubWiFi) seedNetworks() {
	s.state.Networks = []WiFiNetwork{
		{Path: "/net/1", SSID: "Home-5G", Type: "psk", Signal: -4500, Connected: true, Known: true},
		{Path: "/net/2", SSID: "CoffeeShop", Type: "open", Signal: -6200},
		{Path: "/net/3", SSID: "GuestNet", Type: "psk", Signal: -7400},
	}
	s.state.ConnectedSSID = "Home-5G"
}

func (s *stubWiFi) State() WiFiState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.state
	out.Networks = slices.Clone(s.state.Networks)
	return out
}

func (s *stubWiFi) Version() uint64 { return s.version.Load() }

func (s *stubWiFi) SetPowered(on bool) error {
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

func (s *stubWiFi) Scan() error { return nil }

// ScanAsync is a no-op: the stub has no background scanning.
func (s *stubWiFi) ScanAsync() {}

// SetPoweredAsync applies synchronously so tests stay deterministic.
func (s *stubWiFi) SetPoweredAsync(on bool) { _ = s.SetPowered(on) }

func (s *stubWiFi) PrewarmScan() {}

func (s *stubWiFi) Connect(net WiFiNetwork, passphrase string) error {
	if net.Type != "open" && !net.Known && passphrase == "" {
		return ErrPassphraseRequired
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

func (s *stubWiFi) DropNetwork(path dbus.ObjectPath) {
	s.mu.Lock()
	s.state.Networks = slices.DeleteFunc(s.state.Networks, func(n WiFiNetwork) bool {
		return n.Path == path
	})
	s.mu.Unlock()
}

func (s *stubWiFi) ForgetNetwork(path dbus.ObjectPath) error {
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

func (s *stubWiFi) Close() error { return nil }

type stubBluetooth struct {
	mu      sync.RWMutex
	state   BluetoothState
	version atomic.Uint64
}

func newStubBluetooth() *stubBluetooth {
	s := &stubBluetooth{
		state: BluetoothState{
			Available: true,
			Powered:   true,
		},
	}
	s.seedDevices()
	return s
}

func (s *stubBluetooth) seedDevices() {
	s.state.Devices = []BluetoothDevice{
		{Path: "/bt/1", Address: "AA:BB:CC:11:22:33", Name: "8BitDo Pro 2", Kind: BTKindGamepad, Paired: true, Connected: true},
		{Path: "/bt/2", Address: "AA:BB:CC:44:55:66", Name: "AirPods Pro", Kind: BTKindAudio, Paired: true},
		{Path: "/bt/3", Address: "AA:BB:CC:77:88:99", Name: "Sony WH-1000XM5", Kind: BTKindAudio},
	}
}

func (s *stubBluetooth) State() BluetoothState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.state
	out.Devices = slices.Clone(s.state.Devices)
	return out
}

func (s *stubBluetooth) Version() uint64 { return s.version.Load() }

func (s *stubBluetooth) SetPowered(on bool) error {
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

func (s *stubBluetooth) StartDiscovery() error {
	s.mu.Lock()
	if s.state.Powered {
		s.state.Discovering = true
	}
	s.mu.Unlock()
	return nil
}

func (s *stubBluetooth) StopDiscovery() error {
	s.mu.Lock()
	s.state.Discovering = false
	s.mu.Unlock()
	return nil
}

// StartDiscoveryAsync is a no-op: the stub has no background discovery.
func (s *stubBluetooth) StartDiscoveryAsync() {}

// StopDiscoveryAsync is a no-op: the stub has no background discovery.
func (s *stubBluetooth) StopDiscoveryAsync() {}

// SetPoweredAsync applies synchronously so tests stay deterministic.
func (s *stubBluetooth) SetPoweredAsync(on bool) { _ = s.SetPowered(on) }

func (s *stubBluetooth) Connect(path dbus.ObjectPath) error {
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

func (s *stubBluetooth) Disconnect(path dbus.ObjectPath) error {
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

func (s *stubBluetooth) DropDevice(path dbus.ObjectPath) {
	s.mu.Lock()
	s.state.Devices = slices.DeleteFunc(s.state.Devices, func(d BluetoothDevice) bool {
		return d.Path == path
	})
	s.mu.Unlock()
}

func (s *stubBluetooth) Unpair(path dbus.ObjectPath) error {
	s.DropDevice(path)
	return nil
}

func (s *stubBluetooth) Close() error { return nil }
