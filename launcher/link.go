// link.go is the link domain: Wi-Fi and Bluetooth state and connections over
// one D-Bus connection — the shared signal-loop plumbing, the iwd and BlueZ
// backends, and the desktop/test simulator stubs. The domain publishes its
// own connected/disconnected transitions as worded notices; what to do about
// a connected device (audio route, controller port) is the consumer's call.
package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"runtime"
	"slices"
	"strings"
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
	ForgetNetwork(path dbus.ObjectPath) error
	DropNetwork(path dbus.ObjectPath)
	Close() error
}

// NewWiFiService creates a D-Bus iwd client on Linux or a simulator stub
// elsewhere. notify receives the domain's worded connectivity toasts; it runs
// on the backend's refresh goroutine and must dispatch itself if it touches
// UI state.
func NewWiFiService(notify func(NoticeOptions)) WiFiBackend {
	if runtime.GOOS != "linux" {
		return newStubWiFi()
	}
	return newIWDClient(notify)
}

// --- Transition wording ---
//
// The backends diff their own state on every refresh and publish the
// transitions through the notify hook they were constructed with. Gamepads
// get no Bluetooth toast: they surface as controller events with their
// player port instead.

// wifiNotice words a Wi-Fi connectivity transition between two connected
// SSIDs; false when the state did not cross the connected boundary.
func wifiNotice(prev, next string) (NoticeOptions, bool) {
	switch {
	case next != "" && next != prev:
		return NoticeOptions{Icon: IconWifi, Title: "Wi-Fi Connected", Subtitle: next, Placement: noticeTopLeft}, true
	case next == "" && prev != "":
		return NoticeOptions{Icon: IconWifiOff, Title: "Wi-Fi Disconnected", Subtitle: prev, Placement: noticeTopLeft}, true
	}
	return NoticeOptions{}, false
}

// btDeviceNotice words one Bluetooth peripheral transition.
func btDeviceNotice(connected bool, d BluetoothDevice) (NoticeOptions, bool) {
	if d.Kind == BTKindGamepad {
		return NoticeOptions{}, false
	}
	if connected {
		return NoticeOptions{
			Icon: IconBluetoothConnected, Tint: noticeNeutral, Title: "Bluetooth Connected",
			Subtitle: d.Name + " · " + d.Kind.String(), Placement: noticeTopLeft,
		}, true
	}
	return NoticeOptions{Icon: IconBluetoothOff, Tint: noticeNeutral, Title: "Bluetooth Disconnected", Subtitle: d.Name, Placement: noticeTopLeft}, true
}

// diffBluetoothDevices reports the device transitions between two connected
// sets, keyed by address when present and name otherwise.
func diffBluetoothDevices(old, next []BluetoothDevice) (added, removed []BluetoothDevice) {
	key := func(d BluetoothDevice) string {
		if d.Address != "" {
			return d.Address
		}
		return d.Name
	}
	oldKeys := make(map[string]bool, len(old))
	for _, d := range old {
		oldKeys[key(d)] = true
	}
	nextKeys := make(map[string]bool, len(next))
	for _, d := range next {
		nextKeys[key(d)] = true
	}
	for _, d := range next {
		if !oldKeys[key(d)] {
			added = append(added, d)
		}
	}
	for _, d := range old {
		if !nextKeys[key(d)] {
			removed = append(removed, d)
		}
	}
	return added, removed
}

// --- Linux iwd D-Bus client ---

const (
	iwdService           = "net.connman.iwd"
	iwdAgentMgrPath      = "/net/connman/iwd"
	iwdAgentPath         = dbus.ObjectPath("/org/minime/iwd_agent")
	iwdDeviceIface       = "net.connman.iwd.Device"
	iwdStationIface      = "net.connman.iwd.Station"
	iwdNetworkIface      = "net.connman.iwd.Network"
	iwdKnownNetworkIface = "net.connman.iwd.KnownNetwork"
	iwdAgentIface        = "net.connman.iwd.Agent"
	iwdAgentMgr          = "net.connman.iwd.AgentManager"
	dbusPropsIface       = "org.freedesktop.DBus.Properties"
	dbusObjMgrIface      = "org.freedesktop.DBus.ObjectManager"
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

	// notify words the domain's connectivity transitions; prevSSID is the
	// connected SSID the last refresh reported, for the diff.
	notify   func(NoticeOptions)
	prevSSID string

	dbusLoop
}

func newIWDClient(notify func(NoticeOptions)) *iwdClient {
	c := &iwdClient{
		passphrases: make(map[dbus.ObjectPath]string),
		askedPass:   make(map[dbus.ObjectPath]bool),
		notify:      notify,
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

// ForgetNetwork removes the network's known-network profile from iwd; iwd
// disconnects it first if it is the active connection.
func (c *iwdClient) ForgetNetwork(path dbus.ObjectPath) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil || path == "" {
		return nil
	}

	obj := conn.Object(iwdService, path)
	var known dbus.ObjectPath
	if err := iwdCall(obj, dbusPropsIface+".Get", 0, iwdNetworkIface, "KnownNetwork").Store(&known); err != nil {
		return err
	}
	if err := iwdCall(conn.Object(iwdService, known), iwdKnownNetworkIface+".Forget", 0).Err; err != nil {
		return err
	}
	c.DropNetwork(path)
	c.refreshObjects()
	return nil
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
	prev := c.prevSSID
	c.prevSSID = connectedSSID
	c.mu.Unlock()

	if n, ok := wifiNotice(prev, connectedSSID); ok && c.notify != nil {
		c.notify(n)
	}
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

// BluetoothKind classifies supported Bluetooth peripherals.
type BluetoothKind int

const (
	BTKindUnknown BluetoothKind = iota
	BTKindAudio
	BTKindGamepad
)

// String returns a short display label for the device kind.
func (k BluetoothKind) String() string {
	switch k {
	case BTKindAudio:
		return "Audio"
	case BTKindGamepad:
		return "Gamepad"
	default:
		return "Device"
	}
}

// BluetoothDevice represents a filtered audio or gamepad BlueZ device.
type BluetoothDevice struct {
	Path       dbus.ObjectPath
	Address    string
	Name       string
	Kind       BluetoothKind
	Paired     bool
	Connected  bool
	Connecting bool
}

// BluetoothState is a consistent snapshot of the Bluetooth subsystem.
type BluetoothState struct {
	Available   bool
	Powered     bool
	Discovering bool
	Devices     []BluetoothDevice
}

// BluetoothBackend abstracts BlueZ for Linux D-Bus and desktop/test simulation.
type BluetoothBackend interface {
	State() BluetoothState
	SetPowered(on bool) error
	SetPoweredAsync(on bool)
	StartDiscovery() error
	StartDiscoveryAsync()
	StopDiscovery() error
	StopDiscoveryAsync()
	Connect(path dbus.ObjectPath) error
	Disconnect(path dbus.ObjectPath) error
	Unpair(path dbus.ObjectPath) error
	DropDevice(path dbus.ObjectPath)
	Close() error
}

// NewBluetoothService creates a D-Bus BlueZ client on Linux or a simulator
// stub elsewhere. notify receives the domain's worded device toasts; it runs
// on the backend's refresh goroutine and must dispatch itself if it touches
// UI state.
func NewBluetoothService(notify func(NoticeOptions)) BluetoothBackend {
	if runtime.GOOS != "linux" {
		return newStubBluetooth()
	}
	return newBluezClient(notify)
}

// classifyBTDevice returns BTKindAudio, BTKindGamepad, or BTKindUnknown for unsupported devices.
func classifyBTDevice(class uint32, icon string, uuids []string) BluetoothKind {
	major := (class >> 8) & 0x1F
	switch major {
	case 0x04: // Audio/Video
		return BTKindAudio
	case 0x05: // Peripheral
		minor := (class >> 2) & 0x3F
		if minor == 0x01 || minor == 0x02 { // Joystick / Gamepad
			return BTKindGamepad
		}
	}

	if strings.HasPrefix(icon, "audio-") {
		return BTKindAudio
	}
	if icon == "input-gaming" {
		return BTKindGamepad
	}

	for _, u := range uuids {
		lu := strings.ToLower(u)
		switch {
		case strings.HasPrefix(lu, "0000110b"), // A2DP Sink
			strings.HasPrefix(lu, "0000110d"), // Advanced Audio Distribution
			strings.HasPrefix(lu, "0000111e"): // Handsfree
			return BTKindAudio
		case strings.HasPrefix(lu, "00001124"), // HID
			strings.HasPrefix(lu, "00001812"): // HID over GATT
			return BTKindGamepad
		}
	}
	return BTKindUnknown
}

// --- Linux BlueZ D-Bus client ---

const (
	bluezService      = "org.bluez"
	bluezAgentMgrPath = "/org/bluez"
	bluezAgentPath    = dbus.ObjectPath("/org/minime/bt_agent")
	bluezAdapterIface = "org.bluez.Adapter1"
	bluezDeviceIface  = "org.bluez.Device1"
	bluezAgentIface   = "org.bluez.Agent1"
	bluezAgentMgr     = "org.bluez.AgentManager1"
)

type bluezClient struct {
	mu          sync.RWMutex
	conn        *dbus.Conn
	adapterPath dbus.ObjectPath
	state       BluetoothState
	connecting  map[dbus.ObjectPath]bool

	// notify words the domain's device transitions; prevConnected is the
	// connected-device set the last refresh reported, for the diff.
	notify        func(NoticeOptions)
	prevConnected []BluetoothDevice

	dbusLoop
}

func newBluezClient(notify func(NoticeOptions)) *bluezClient {
	c := &bluezClient{
		connecting: make(map[dbus.ObjectPath]bool),
		notify:     notify,
		dbusLoop:   newDBusLoop(),
	}

	conn, err := dbus.SystemBus()
	if err != nil {
		return c
	}
	c.conn = conn

	_ = conn.Export(c, bluezAgentPath, bluezAgentIface)
	_ = conn.Object(bluezService, bluezAgentMgrPath).Call(
		bluezAgentMgr+".RegisterAgent", 0, bluezAgentPath, "NoInputNoOutput",
	).Err
	_ = conn.Object(bluezService, bluezAgentMgrPath).Call(
		bluezAgentMgr+".RequestDefaultAgent", 0, bluezAgentPath,
	).Err

	_ = conn.AddMatchSignal(
		dbus.WithMatchSender(bluezService),
		dbus.WithMatchInterface(dbusPropsIface),
		dbus.WithMatchMember("PropertiesChanged"),
	)
	_ = conn.AddMatchSignal(
		dbus.WithMatchSender(bluezService),
		dbus.WithMatchInterface(dbusObjMgrIface),
	)

	c.refreshObjects()

	conn.Signal(c.sigCh)
	c.wg.Go(func() {
		c.run(c.refreshObjects)
	})

	return c
}

func (c *bluezClient) State() BluetoothState {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := c.state
	out.Devices = slices.Clone(c.state.Devices)
	return out
}

func (c *bluezClient) SetPowered(on bool) error {
	c.mu.RLock()
	conn := c.conn
	adapter := c.adapterPath
	c.mu.RUnlock()

	if conn == nil || adapter == "" {
		return nil
	}

	if !on {
		_ = c.StopDiscovery()
	}

	err := conn.Object(bluezService, adapter).Call(
		dbusPropsIface+".Set", 0, bluezAdapterIface, "Powered", dbus.MakeVariant(on),
	).Err
	if err == nil {
		c.mu.Lock()
		c.state.Powered = on
		if !on {
			c.state.Discovering = false
		}
		c.mu.Unlock()
		c.refreshObjects()
	}
	return err
}

func (c *bluezClient) StartDiscovery() error {
	c.mu.RLock()
	conn := c.conn
	adapter := c.adapterPath
	powered := c.state.Powered
	discovering := c.state.Discovering
	c.mu.RUnlock()

	if conn == nil || adapter == "" || !powered || discovering {
		return nil
	}

	filter := map[string]dbus.Variant{
		"Transport": dbus.MakeVariant("auto"),
	}
	_ = conn.Object(bluezService, adapter).Call(bluezAdapterIface+".SetDiscoveryFilter", 0, filter).Err
	err := conn.Object(bluezService, adapter).Call(bluezAdapterIface+".StartDiscovery", 0).Err
	if err == nil {
		c.mu.Lock()
		c.state.Discovering = true
		c.mu.Unlock()
	}
	return err
}

func (c *bluezClient) StopDiscovery() error {
	c.mu.RLock()
	conn := c.conn
	adapter := c.adapterPath
	discovering := c.state.Discovering
	c.mu.RUnlock()

	if conn == nil || adapter == "" || !discovering {
		return nil
	}

	err := conn.Object(bluezService, adapter).Call(bluezAdapterIface+".StopDiscovery", 0).Err
	c.mu.Lock()
	c.state.Discovering = false
	c.mu.Unlock()
	return err
}

func (c *bluezClient) Connect(path dbus.ObjectPath) error {
	c.mu.RLock()
	conn := c.conn
	var paired bool
	for _, d := range c.state.Devices {
		if d.Path == path {
			paired = d.Paired
			break
		}
	}
	c.mu.RUnlock()

	if conn == nil {
		return errors.New("dbus unavailable")
	}

	c.mu.Lock()
	c.connecting[path] = true
	c.mu.Unlock()
	c.refreshObjects()

	defer func() {
		c.mu.Lock()
		delete(c.connecting, path)
		c.mu.Unlock()
		c.refreshObjects()
	}()

	// BlueZ recommends pausing discovery during Pair/Connect for reliable handshakes.
	wasDiscovering := c.State().Discovering
	if wasDiscovering {
		_ = c.StopDiscovery()
		defer func() {
			if c.State().Powered {
				_ = c.StartDiscovery()
			}
		}()
	}

	obj := conn.Object(bluezService, path)
	if !paired {
		if err := obj.Call(bluezDeviceIface+".Pair", 0).Err; err != nil {
			return err
		}
		_ = obj.Call(dbusPropsIface+".Set", 0, bluezDeviceIface, "Trusted", dbus.MakeVariant(true)).Err
	}
	return obj.Call(bluezDeviceIface+".Connect", 0).Err
}

func (c *bluezClient) Disconnect(path dbus.ObjectPath) error {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	if conn == nil {
		return errors.New("dbus unavailable")
	}
	err := conn.Object(bluezService, path).Call(bluezDeviceIface+".Disconnect", 0).Err
	c.refreshObjects()
	return err
}

func (c *bluezClient) DropDevice(path dbus.ObjectPath) {
	c.mu.Lock()
	c.state.Devices = slices.DeleteFunc(c.state.Devices, func(d BluetoothDevice) bool {
		return d.Path == path
	})
	c.mu.Unlock()
}

// Unpair removes the device from the adapter; BlueZ disconnects it first if
// it is connected.
func (c *bluezClient) Unpair(path dbus.ObjectPath) error {
	c.mu.RLock()
	conn := c.conn
	adapter := c.adapterPath
	c.mu.RUnlock()
	if conn == nil || adapter == "" {
		return nil
	}
	if err := conn.Object(bluezService, adapter).Call(bluezAdapterIface+".RemoveDevice", 0, path).Err; err != nil {
		return err
	}
	c.DropDevice(path)
	c.refreshObjects()
	return nil
}

func (c *bluezClient) Close() error {
	c.closeOnce.Do(func() {
		_ = c.StopDiscovery()
		close(c.stopCh)
		if c.conn != nil {
			_ = c.conn.Object(bluezService, bluezAgentMgrPath).Call(
				bluezAgentMgr+".UnregisterAgent", 0, bluezAgentPath,
			).Err
		}
	})
	c.wg.Wait()
	return nil
}

// org.bluez.Agent1 methods (NoInputNoOutput)
func (c *bluezClient) Release() *dbus.Error { return nil }
func (c *bluezClient) Cancel() *dbus.Error  { return nil }
func (c *bluezClient) RequestConfirmation(dbus.ObjectPath, uint32) *dbus.Error {
	return nil
}
func (c *bluezClient) RequestAuthorization(dbus.ObjectPath) *dbus.Error { return nil }
func (c *bluezClient) AuthorizeService(dbus.ObjectPath, string) *dbus.Error {
	return nil
}

func (c *bluezClient) refreshObjects() {
	if c.conn == nil {
		return
	}

	var objs map[dbus.ObjectPath]map[string]map[string]dbus.Variant
	if err := c.conn.Object(bluezService, "/").Call(dbusObjMgrIface+".GetManagedObjects", 0).Store(&objs); err != nil {
		return
	}

	var adapterPath dbus.ObjectPath
	var powered, discovering bool
	var devices []BluetoothDevice

	c.mu.RLock()
	connectingSnapshot := make(map[dbus.ObjectPath]bool, len(c.connecting))
	maps.Copy(connectingSnapshot, c.connecting)
	c.mu.RUnlock()

	for path, ifaces := range objs {
		if ad, ok := ifaces[bluezAdapterIface]; ok && adapterPath == "" {
			adapterPath = path
			if v, ok := ad["Powered"].Value().(bool); ok {
				powered = v
			}
			if v, ok := ad["Discovering"].Value().(bool); ok {
				discovering = v
			}
		}
		if dev, ok := ifaces[bluezDeviceIface]; ok {
			class, _ := dev["Class"].Value().(uint32)
			icon, _ := dev["Icon"].Value().(string)
			uuids, _ := dev["UUIDs"].Value().([]string)
			kind := classifyBTDevice(class, icon, uuids)
			if kind == BTKindUnknown {
				continue
			}
			addr, _ := dev["Address"].Value().(string)
			name, _ := dev["Alias"].Value().(string)
			if name == "" {
				name, _ = dev["Name"].Value().(string)
			}
			if name == "" {
				name = addr
			}
			paired, _ := dev["Paired"].Value().(bool)
			connected, _ := dev["Connected"].Value().(bool)

			devices = append(devices, BluetoothDevice{
				Path:       path,
				Address:    addr,
				Name:       name,
				Kind:       kind,
				Paired:     paired,
				Connected:  connected,
				Connecting: connectingSnapshot[path],
			})
		}
	}

	// Connected devices first, then paired, then by name.
	slices.SortFunc(devices, func(a, b BluetoothDevice) int {
		return cmp.Or(
			cmp.Compare(boolRank(b.Connected), boolRank(a.Connected)),
			cmp.Compare(boolRank(b.Paired), boolRank(a.Paired)),
			cmp.Compare(a.Name, b.Name),
		)
	})

	c.mu.Lock()
	c.adapterPath = adapterPath
	c.state.Available = adapterPath != ""
	c.state.Powered = powered
	c.state.Discovering = discovering
	c.state.Devices = devices
	c.mu.Unlock()

	c.publishDeviceDiff(devices)
}

// publishDeviceDiff words the connected/disconnected transitions between the
// last refresh and this one.
func (c *bluezClient) publishDeviceDiff(devices []BluetoothDevice) {
	connected := make([]BluetoothDevice, 0, len(devices))
	for _, d := range devices {
		if d.Connected {
			connected = append(connected, d)
		}
	}

	c.mu.Lock()
	prev := c.prevConnected
	c.prevConnected = connected
	c.mu.Unlock()

	added, removed := diffBluetoothDevices(prev, connected)
	if c.notify == nil {
		return
	}
	for _, d := range added {
		if n, ok := btDeviceNotice(true, d); ok {
			c.notify(n)
		}
	}
	for _, d := range removed {
		if n, ok := btDeviceNotice(false, d); ok {
			c.notify(n)
		}
	}
}

// boolRank orders booleans by precedence: true sorts before false.
func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}

// SetPoweredAsync powers the adapter on the backend's worker group, starting
// discovery when powering on.
func (c *bluezClient) SetPoweredAsync(on bool) {
	c.wg.Go(func() {
		if err := c.SetPowered(on); err == nil && on {
			_ = c.StartDiscovery()
		}
	})
}

// StartDiscoveryAsync runs StartDiscovery on the backend's worker group.
func (c *bluezClient) StartDiscoveryAsync() {
	c.wg.Go(func() { _ = c.StartDiscovery() })
}

// StopDiscoveryAsync runs StopDiscovery on the backend's worker group.
func (c *bluezClient) StopDiscoveryAsync() {
	c.wg.Go(func() { _ = c.StopDiscovery() })
}

// --- macOS / Non-Linux Simulator Stub ---

type stubBluetooth struct {
	mu    sync.RWMutex
	state BluetoothState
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

// --- Wi-Fi page policy ---

// WiFiScanPolicy paces the Wi-Fi page's background scans: they start 5s apart
// and double up to 30s while the page idles, resetting whenever the user
// interacts so a fresh list appears quickly again.
type WiFiScanPolicy struct {
	interval time.Duration
	last     time.Time
}

// Reset returns the cadence to its fastest step with no scan scheduled; call
// it on user interaction and power toggles.
func (p *WiFiScanPolicy) Reset() {
	p.interval = 5 * time.Second
	p.last = time.Time{}
}

// Kick schedules the next scan a full interval out; call it right after
// issuing the entry scan on page open or a power toggle.
func (p *WiFiScanPolicy) Kick() { p.last = time.Now() }

// Tick fires a background scan when the current interval has elapsed and the
// radio is idle. Call it once per UI frame while the Wi-Fi page is open.
func (p *WiFiScanPolicy) Tick(w WiFiBackend) {
	if w == nil {
		return
	}
	st := w.State()
	if !st.Available || !st.Powered || st.Scanning || st.ConnectingPath != "" {
		return
	}
	if p.interval <= 0 {
		p.interval = 5 * time.Second
	}
	if time.Since(p.last) >= p.interval {
		p.last = time.Now()
		p.interval = min(30*time.Second, p.interval*2)
		w.ScanAsync()
	}
}

// ConnectNetwork joins net and reconciles after a failed attempt: a wrong
// passphrase is reported through onWrongPass, and a stale or unavailable
// network is dropped and followed by a refresh scan. It blocks; run it on a
// goroutine.
func ConnectNetwork(w WiFiBackend, net WiFiNetwork, passphrase string, onWrongPass func()) {
	err := w.Connect(net, passphrase)
	if err == nil {
		return
	}
	if errors.Is(err, ErrWrongPassphrase) {
		onWrongPass()
		return
	}
	// Silently drop stale/unavailable network and refresh scan.
	w.DropNetwork(net.Path)
	_ = w.Scan()
}
