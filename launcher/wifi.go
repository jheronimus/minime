package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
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

// ErrPassphraseRequired is returned by Connect when a secured network needs a
// passphrase the caller did not provide.
var ErrPassphraseRequired = errors.New("passphrase required")

// WiFiBackend abstracts iwd for Linux D-Bus and desktop/test simulation.
type WiFiBackend interface {
	State() WiFiState
	SetPowered(on bool) error
	SetPoweredAsync(on bool)
	Scan() error
	ScanAsync()
	PrewarmScan()
	Connect(net WiFiNetwork, passphrase string) error
	DropNetwork(path dbus.ObjectPath)
	Close() error
}

// NewWiFiService creates a D-Bus iwd client on Linux or a simulator stub elsewhere.
func NewWiFiService() WiFiBackend {
	if runtime.GOOS != "linux" {
		return newStubWiFi()
	}
	return newIWDClient()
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
	devPath  dbus.ObjectPath
	state    WiFiState
	lastScan time.Time

	passMu      sync.Mutex
	passphrases map[dbus.ObjectPath]string
	askedPass   map[dbus.ObjectPath]bool

	dbusLoop
}

func newIWDClient() *iwdClient {
	c := &iwdClient{
		passphrases: make(map[dbus.ObjectPath]string),
		askedPass:   make(map[dbus.ObjectPath]bool),
		dbusLoop:    newDBusLoop(),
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

	conn.Signal(c.sigCh)
	c.wg.Go(func() {
		c.run(c.refreshObjects)
	})
	// Signals are the fast path; the slow ticker guarantees the cached state
	// can never freeze on a missed signal or a wedged scan.
	c.wg.Go(c.refreshLoop)

	return c
}

// dbusCallTimeout bounds every iwd round trip so a hung daemon can never
// stall the refresh loops.
const dbusCallTimeout = 5 * time.Second

// refreshLoop re-reads iwd state on a slow ticker.
func (c *iwdClient) refreshLoop() {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			c.refreshObjects()
		}
	}
}

func (c *iwdClient) State() WiFiState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.state
	out.Networks = slices.Clone(c.state.Networks)
	return out
}

func (c *iwdClient) SetPowered(on bool) error {
	c.mu.RLock()
	conn := c.conn
	devPath := c.devPath
	c.mu.RUnlock()

	if conn == nil || devPath == "" {
		return nil
	}

	err := iwdCall(conn.Object(iwdService, devPath),
		dbusPropsIface+".Set", 0, iwdDeviceIface, "Powered", dbus.MakeVariant(on)).Err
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

// iwdCall issues a bounded D-Bus method call: godbus Call has no default
// timeout, and a hung call would freeze the refresh loops and freeze the
// cached Wi-Fi state forever.
func iwdCall(obj dbus.BusObject, method string, flags dbus.Flags, args ...any) *dbus.Call {
	ctx, cancel := context.WithTimeout(context.Background(), dbusCallTimeout)
	defer cancel()
	return obj.CallWithContext(ctx, method, flags, args...)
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

	err := iwdCall(conn.Object(iwdService, devPath), iwdStationIface+".Scan", 0).Err
	if err != nil {
		fmt.Fprintf(os.Stderr, "wifi: scan request failed: %v\n", err)
	}
	return err
}

func (c *iwdClient) PrewarmScan() {
	c.mu.RLock()
	shouldScan := c.state.Available && c.state.Powered && !c.state.Scanning &&
		c.state.ConnectingPath == "" && time.Since(c.lastScan) > 15*time.Second
	c.mu.RUnlock()
	if shouldScan {
		c.ScanAsync()
	}
}

// ScanAsync runs a scan on the backend's worker group so callers never spawn
// untracked goroutines.
func (c *iwdClient) ScanAsync() {
	c.wg.Go(func() { _ = c.Scan() })
}

// SetPoweredAsync powers the device on the backend's worker group, kicking
// off a scan when powering on.
func (c *iwdClient) SetPoweredAsync(on bool) {
	c.wg.Go(func() {
		if err := c.SetPowered(on); err == nil && on {
			_ = c.Scan()
		}
	})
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

	// Association can legitimately take tens of seconds (handshake retries,
	// agent passphrase); bound it so it can still never hang forever.
	connCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	err := conn.Object(iwdService, net.Path).CallWithContext(connCtx, iwdNetworkIface+".Connect", 0).Err
	cancel()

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
	c.state.Networks = slices.DeleteFunc(c.state.Networks, func(n WiFiNetwork) bool {
		return n.Path == path
	})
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

func (c *iwdClient) refreshObjects() {
	if c.conn == nil {
		return
	}

	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := iwdCall(c.conn.Object(iwdService, "/"), dbusObjMgrIface+".GetManagedObjects", 0).Store(&objs); err != nil {
		fmt.Fprintf(os.Stderr, "wifi: GetManagedObjects failed: %v\n", err)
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

	// The connected SSID comes straight from the Network object so the status
	// icon and menu row are correct at boot, before any scan results exist.
	if connectedPath != "" {
		if np := netProps[connectedPath]; np != nil {
			if name, _ := np["Name"].Value().(string); name != "" {
				connectedSSID = name
			}
		}
	}

	if devPath != "" && powered {
		var ordered []iwdOrderedNetwork
		if err := iwdCall(c.conn.Object(iwdService, devPath), iwdStationIface+".GetOrderedNetworks", 0).Store(&ordered); err != nil {
			fmt.Fprintf(os.Stderr, "wifi: GetOrderedNetworks failed: %v\n", err)
		} else {
			for _, o := range ordered {
				np := netProps[o.Path]
				ssid, _ := np["Name"].Value().(string)
				typ, _ := np["Type"].Value().(string)
				conn, _ := np["Connected"].Value().(bool)
				_, known := np["KnownNetwork"]
				if o.Path == connectedPath {
					conn = true
				}
				if conn && ssid != "" && connectedSSID == "" {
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
	mu    sync.RWMutex
	state WiFiState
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

func (s *stubWiFi) Close() error { return nil }
