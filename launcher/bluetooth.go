package main

import (
	"cmp"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
)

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
	DropDevice(path dbus.ObjectPath)
	Close() error
}

const bluetoothMount = "/var/lib/bluetooth"

// mountBluetoothState mounts the boot card's BlueZ state image at its live
// system path. BlueZ address-named paths cannot be represented in FAT32.
func mountBluetoothState(configDir string) error {
	img := filepath.Join(configDir, "bluetooth", "state.fs")
	if _, err := os.Stat(img); err != nil {
		return nil
	}
	_ = os.MkdirAll(bluetoothMount, 0755)
	return exec.Command("mount", "-o", "loop,noatime", img, bluetoothMount).Run()
}

// NewBluetoothService creates a D-Bus BlueZ client on Linux or a simulator stub elsewhere.
func NewBluetoothService() BluetoothBackend {
	if runtime.GOOS != "linux" {
		return newStubBluetooth()
	}
	return newBluezClient()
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

	dbusLoop
}

func newBluezClient() *bluezClient {
	c := &bluezClient{
		connecting: make(map[dbus.ObjectPath]bool),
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
	for k, v := range c.connecting {
		connectingSnapshot[k] = v
	}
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

func (s *stubBluetooth) Close() error { return nil }
