package main

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// ErrWrongPassphrase indicates Wi-Fi authentication failed due to an invalid passphrase.
var ErrWrongPassphrase = errors.New("wrong passphrase")

// WiFiNetwork represents a discovered or known Wi-Fi network.
type WiFiNetwork struct {
	Path      dbus.ObjectPath
	SSID      string
	Type      string // "psk", "open", "8021x"
	Signal    int16  // dBm * 100 (e.g. -6500)
	Connected bool
	Known     bool
}

// WiFiState is a consistent snapshot of the Wi-Fi subsystem.
type WiFiState struct {
	Available      bool
	Powered        bool
	Scanning       bool
	ConnectedSSID  string
	ConnectingPath dbus.ObjectPath
	Networks       []WiFiNetwork
}

// WiFiBackend abstracts iwd for Linux D-Bus and desktop/test simulation.
type WiFiBackend interface {
	State() WiFiState
	SetPowered(on bool) error
	Scan() error
	PrewarmScan()
	Connect(net WiFiNetwork, passphrase string) error
	DropNetwork(path dbus.ObjectPath)
	Close() error
}

// NewWiFiService creates a D-Bus iwd client on Linux or a simulator stub elsewhere.
func NewWiFiService(settings *SettingsStore) WiFiBackend {
	if runtime.GOOS != "linux" {
		return newStubWiFi(settings)
	}
	return newIWDClient(settings)
}

// --- Linux iwd D-Bus client ---

const (
	iwdService      = "net.connman.iwd"
	iwdAgentMgrPath = "/net/connman/iwd"
	iwdAgentPath    = dbus.ObjectPath("/org/minime/iwd_agent")
	iwdDeviceIface  = "net.connman.iwd.Device"
	iwdStationIface = "net.connman.iwd.Station"
	iwdNetworkIface = "net.connman.iwd.Network"
	iwdAgentIface   = "net.connman.iwd.Agent"
	iwdAgentMgr     = "net.connman.iwd.AgentManager"
	dbusPropsIface  = "org.freedesktop.DBus.Properties"
	dbusObjMgrIface = "org.freedesktop.DBus.ObjectManager"
)

type iwdOrderedNetwork struct {
	Path   dbus.ObjectPath
	Signal int16
}

type iwdClient struct {
	mu       sync.RWMutex
	conn     *dbus.Conn
	settings *SettingsStore
	devPath  dbus.ObjectPath
	state    WiFiState
	lastScan time.Time

	passMu      sync.Mutex
	passphrases map[dbus.ObjectPath]string
	askedPass   map[dbus.ObjectPath]bool

	stopCh    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup
}

func newIWDClient(settings *SettingsStore) *iwdClient {
	c := &iwdClient{
		settings:    settings,
		passphrases: make(map[dbus.ObjectPath]string),
		askedPass:   make(map[dbus.ObjectPath]bool),
		stopCh:      make(chan struct{}),
	}

	conn, err := dbus.SystemBus()
	if err != nil {
		return c
	}
	c.conn = conn

	_ = conn.Export(c, iwdAgentPath, iwdAgentIface)
	_ = conn.Object(iwdService, iwdAgentMgrPath).Call(iwdAgentMgr+".RegisterAgent", 0, iwdAgentPath).Err

	_ = conn.AddMatchSignal(
		dbus.WithMatchSender(iwdService),
		dbus.WithMatchInterface(dbusPropsIface),
		dbus.WithMatchMember("PropertiesChanged"),
	)
	_ = conn.AddMatchSignal(
		dbus.WithMatchSender(iwdService),
		dbus.WithMatchInterface(dbusObjMgrIface),
	)

	c.refreshObjects()
	c.applySavedPower()

	sigCh := make(chan *dbus.Signal, 32)
	conn.Signal(sigCh)
	c.wg.Go(func() {
		c.signalLoop(sigCh)
	})

	return c
}

func (c *iwdClient) applySavedPower() {
	if c.settings == nil {
		return
	}
	snap := c.settings.Snapshot()
	if snap.WiFiEnabled != nil {
		_ = c.setPoweredInternal(*snap.WiFiEnabled, false)
	}
}

func (c *iwdClient) State() WiFiState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.state
	out.Networks = make([]WiFiNetwork, len(c.state.Networks))
	copy(out.Networks, c.state.Networks)
	return out
}

func (c *iwdClient) SetPowered(on bool) error {
	return c.setPoweredInternal(on, true)
}

func (c *iwdClient) setPoweredInternal(on, persist bool) error {
	if persist && c.settings != nil {
		c.settings.Update(func(s *Settings) {
			v := on
			s.WiFiEnabled = &v
		})
	}

	c.mu.RLock()
	conn := c.conn
	devPath := c.devPath
	c.mu.RUnlock()

	if conn == nil || devPath == "" {
		return nil
	}

	err := conn.Object(iwdService, devPath).Call(
		dbusPropsIface+".Set", 0, iwdDeviceIface, "Powered", dbus.MakeVariant(on),
	).Err
	if err == nil {
		c.mu.Lock()
		c.state.Powered = on
		if !on {
			c.state.Scanning = false
			c.state.ConnectedSSID = ""
			c.state.Networks = nil
		}
		c.mu.Unlock()
		if on {
			c.refreshObjects()
		}
	}
	return err
}

func (c *iwdClient) Scan() error {
	c.mu.RLock()
	conn := c.conn
	devPath := c.devPath
	powered := c.state.Powered
	scanning := c.state.Scanning
	connecting := c.state.ConnectingPath != ""
	c.mu.RUnlock()

	if conn == nil || devPath == "" || !powered || scanning || connecting {
		return nil
	}

	c.mu.Lock()
	c.lastScan = time.Now()
	c.mu.Unlock()

	return conn.Object(iwdService, devPath).Call(iwdStationIface+".Scan", 0).Err
}

func (c *iwdClient) PrewarmScan() {
	c.mu.RLock()
	shouldScan := c.state.Available && c.state.Powered && !c.state.Scanning &&
		c.state.ConnectingPath == "" && time.Since(c.lastScan) > 15*time.Second
	c.mu.RUnlock()
	if shouldScan {
		go func() {
			_ = c.Scan()
		}()
	}
}

func (c *iwdClient) Connect(net WiFiNetwork, passphrase string) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return errors.New("dbus unavailable")
	}

	c.mu.Lock()
	c.state.ConnectingPath = net.Path
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		if c.state.ConnectingPath == net.Path {
			c.state.ConnectingPath = ""
		}
		c.mu.Unlock()
	}()

	c.passMu.Lock()
	if passphrase != "" {
		c.passphrases[net.Path] = passphrase
	} else {
		delete(c.passphrases, net.Path)
	}
	delete(c.askedPass, net.Path)
	c.passMu.Unlock()

	err := conn.Object(iwdService, net.Path).Call(iwdNetworkIface+".Connect", 0).Err

	c.passMu.Lock()
	delete(c.passphrases, net.Path)
	asked := c.askedPass[net.Path]
	delete(c.askedPass, net.Path)
	c.passMu.Unlock()

	if err != nil {
		if asked && passphrase != "" {
			return ErrWrongPassphrase
		}
		return err
	}

	c.refreshObjects()
	return nil
}

func (c *iwdClient) DropNetwork(path dbus.ObjectPath) {
	c.mu.Lock()
	filtered := c.state.Networks[:0]
	for _, n := range c.state.Networks {
		if n.Path != path {
			filtered = append(filtered, n)
		}
	}
	c.state.Networks = filtered
	c.mu.Unlock()
}

func (c *iwdClient) Close() error {
	c.closeOnce.Do(func() {
		close(c.stopCh)
		if c.conn != nil {
			_ = c.conn.Object(iwdService, iwdAgentMgrPath).Call(iwdAgentMgr+".UnregisterAgent", 0, iwdAgentPath).Err
		}
	})
	c.wg.Wait()
	return nil
}

// RequestPassphrase implements net.connman.iwd.Agent.
func (c *iwdClient) RequestPassphrase(network dbus.ObjectPath) (string, *dbus.Error) {
	c.passMu.Lock()
	c.askedPass[network] = true
	pass, ok := c.passphrases[network]
	c.passMu.Unlock()
	if !ok || pass == "" {
		return "", dbus.NewError("net.connman.iwd.Agent.Error.Canceled", nil)
	}
	return pass, nil
}

// Release implements net.connman.iwd.Agent.
func (c *iwdClient) Release() *dbus.Error { return nil }

// Cancel implements net.connman.iwd.Agent.
func (c *iwdClient) Cancel(reason string) *dbus.Error { return nil }

func (c *iwdClient) signalLoop(ch <-chan *dbus.Signal) {
	for {
		select {
		case <-c.stopCh:
			return
		case sig, ok := <-ch:
			if !ok {
				return
			}
			if sig == nil {
				continue
			}
			c.refreshObjects()
		}
	}
}

func (c *iwdClient) refreshObjects() {
	if c.conn == nil {
		return
	}

	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := c.conn.Object(iwdService, "/").Call(dbusObjMgrIface+".GetManagedObjects", 0).Store(&objs); err != nil {
		return
	}

	var devPath dbus.ObjectPath
	var powered, scanning bool
	var connectedPath dbus.ObjectPath
	netProps := make(map[dbus.ObjectPath]map[string]dbus.Variant)

	for path, ifaces := range objs {
		if dev, ok := ifaces[iwdDeviceIface]; ok && devPath == "" {
			devPath = path
			if v, ok := dev["Powered"].Value().(bool); ok {
				powered = v
			}
		}
		if st, ok := ifaces[iwdStationIface]; ok {
			if devPath == "" {
				devPath = path
			}
			if v, ok := st["Scanning"].Value().(bool); ok {
				scanning = v
			}
			if v, ok := st["ConnectedNetwork"].Value().(dbus.ObjectPath); ok {
				connectedPath = v
			}
		}
		if np, ok := ifaces[iwdNetworkIface]; ok {
			netProps[path] = np
		}
	}

	var networks []WiFiNetwork
	var connectedSSID string

	if devPath != "" && powered {
		var ordered []iwdOrderedNetwork
		if err := c.conn.Object(iwdService, devPath).Call(iwdStationIface+".GetOrderedNetworks", 0).Store(&ordered); err == nil {
			for _, o := range ordered {
				np := netProps[o.Path]
				ssid, _ := np["Name"].Value().(string)
				typ, _ := np["Type"].Value().(string)
				conn, _ := np["Connected"].Value().(bool)
				_, known := np["KnownNetwork"]
				if o.Path == connectedPath {
					conn = true
				}
				if conn && ssid != "" {
					connectedSSID = ssid
				}
				if ssid == "" {
					continue
				}
				networks = append(networks, WiFiNetwork{
					Path:      o.Path,
					SSID:      ssid,
					Type:      typ,
					Signal:    o.Signal,
					Connected: conn,
					Known:     known,
				})
			}
		}
	}

	c.mu.Lock()
	c.devPath = devPath
	c.state.Available = devPath != ""
	c.state.Powered = powered
	c.state.Scanning = scanning
	c.state.ConnectedSSID = connectedSSID
	c.state.Networks = networks
	c.mu.Unlock()
}

// --- macOS / Non-Linux Simulator Stub ---

type stubWiFi struct {
	mu       sync.RWMutex
	settings *SettingsStore
	state    WiFiState
}

func newStubWiFi(settings *SettingsStore) *stubWiFi {
	powered := true
	if settings != nil {
		if snap := settings.Snapshot(); snap.WiFiEnabled != nil {
			powered = *snap.WiFiEnabled
		}
	}
	s := &stubWiFi{
		settings: settings,
		state: WiFiState{
			Available: true,
			Powered:   powered,
		},
	}
	if powered {
		s.seedNetworks()
	}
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
	out.Networks = make([]WiFiNetwork, len(s.state.Networks))
	copy(out.Networks, s.state.Networks)
	return out
}

func (s *stubWiFi) SetPowered(on bool) error {
	if s.settings != nil {
		s.settings.Update(func(cfg *Settings) {
			v := on
			cfg.WiFiEnabled = &v
		})
	}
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

func (s *stubWiFi) PrewarmScan() {}

func (s *stubWiFi) Connect(net WiFiNetwork, passphrase string) error {
	if net.Type != "open" && !net.Known && passphrase == "" {
		return fmt.Errorf("passphrase required")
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
	defer s.mu.Unlock()
	filtered := s.state.Networks[:0]
	for _, n := range s.state.Networks {
		if n.Path != path {
			filtered = append(filtered, n)
		}
	}
	s.state.Networks = filtered
}

func (s *stubWiFi) Close() error { return nil }
