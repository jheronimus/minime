package game

import (
	"fmt"
	"io"
	"os"
	"time"
	"unsafe"
)

// Config is what a session needs to start.
type Config struct {
	CorePath string
	ROMPath  string
	// SystemDir is where the core looks for BIOS files and data files.
	SystemDir string
	// SaveDir is where the core keeps its own saves. It lives on the card that
	// holds the ROM.
	SaveDir string
}

// Session is one running core.
//
// Everything a core can reach belongs to the session: the ABI callbacks read
// its frame converter, its sample ring and its controller, and the Ebiten frame
// reads the newest converted picture. The caller owns the session and ends it
// with Close.
type Session struct {
	core    *core
	input   *input
	ring    *ring
	convert converter

	// pixelFormat is what the core last asked the frontend to accept.
	pixelFormat uint32
	// systemDir and saveDir are answered to the core repeatedly, so they are
	// kept as Go strings and copied into core-readable memory per request.
	systemDir string
	saveDir   string
	// options holds the v0 option defaults the core declared.
	options map[string]string
	// strings keeps every C string handed to the core alive.
	strings [][]byte

	geom geometry
	fps  float64

	// tempDir holds the ROM a core could not read from its archive. It is
	// removed on Close, so an extracted game never outlives its session.
	tempDir string

	stop chan struct{}
	done chan struct{}
	run  bool
}

// Open loads the core and the ROM and leaves the session ready to start.
//
// It returns the session and the sample rate the core produces, so the caller
// can hold a player on the ring. The caller must Close the session.
func Open(cfg Config) (*Session, int, error) {
	c, err := loadCore(cfg.CorePath)
	if err != nil {
		return nil, 0, err
	}
	entry, tempDir, err := resolveContent(c.extension(), cfg.ROMPath)
	if err != nil {
		c.detach()
		return nil, 0, err
	}
	rom, err := os.ReadFile(entry)
	if err != nil {
		removeTemp(tempDir)
		c.detach()
		return nil, 0, fmt.Errorf("read ROM %s: %w", entry, err)
	}

	s := &Session{
		core:        c,
		input:       openInput(),
		ring:        newRing(),
		pixelFormat: pixelFormat0RGB1555,
		systemDir:   cfg.SystemDir,
		saveDir:     cfg.SaveDir,
		tempDir:     tempDir,
		options:     make(map[string]string),
		stop:        make(chan struct{}),
		done:        make(chan struct{}),
	}
	c.install(s)
	c.retroInit()

	for port := range uint32(4) {
		c.retroSetControllerPortDevice(port, deviceJoypad)
	}
	if !c.loadGame(entry, rom) {
		_ = s.Close()
		return nil, 0, fmt.Errorf("core refused %s (%d bytes, format %q)", entry, len(rom), c.extension())
	}

	geom, fps, rate := c.avInfo()
	s.fps = fps
	s.applyGeometry(geom)
	s.ring.setRates(rate)
	return s, rate, nil
}

// Start begins the emulation goroutine.
//
// The core runs on its own clock rather than the display's. A frame the display
// has not collected yet is overwritten, so a slow core frame costs one repeated
// picture instead of a stall of the whole pipeline.
func (s *Session) Start() {
	if s.run {
		return
	}
	s.run = true
	go s.loop()
}

func (s *Session) loop() {
	defer close(s.done)
	timer := time.NewTimer(time.Hour)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()

	next := time.Now()
	for {
		s.core.retroRun()

		period := time.Duration(float64(time.Second) / s.fps)
		if period <= 0 {
			period = time.Second / 60
		}
		next = next.Add(period)
		now := time.Now()
		if now.After(next.Add(period)) {
			// More than a frame behind: restart the clock rather than bursting
			// core frames to catch up.
			next = now
		}
		if wait := next.Sub(now); wait > 0 {
			timer.Reset(wait)
			select {
			case <-s.stop:
				return
			case <-timer.C:
			}
			continue
		}
		select {
		case <-s.stop:
			return
		default:
		}
	}
}

// applyGeometry records the size and aspect the core published. A core that
// names an aspect wins over the pixel size, because a handheld's panel and the
// console's pixels disagree.
func (s *Session) applyGeometry(g geometry) {
	if g.Width <= 0 || g.Height <= 0 {
		return
	}
	if g.Aspect <= 0 {
		g.Aspect = float64(g.Width) / float64(g.Height)
	}
	s.geom = g
}

// videoFrame is the video refresh callback's target.
func (s *Session) videoFrame(data unsafe.Pointer, width, height, pitch int) {
	s.convert.format = s.pixelFormat
	s.convert.publish(data, width, height, pitch)
}

// Take returns the newest completed frame, or false when the core has not
// produced one yet. The pixel slice is only valid until the next call: the
// presenter uploads it and the core overwrites it in place.
func (s *Session) Take() (width, height int, rgba []byte, ok bool) {
	f, ok := s.convert.take()
	if !ok {
		return 0, 0, nil, false
	}
	return f.width, f.height, f.rgba, true
}

// Sound is the reader the output player pulls from. It is the ring, so the
// player and the core share one buffer and one rate correction.
func (s *Session) Sound() io.Reader { return s.ring }

// Close stops the core and releases everything the session owns.
func (s *Session) Close() error {
	s.stopCore()
	s.ring.Close()
	s.input.close()
	if s.core != nil {
		s.core.close()
		s.core = nil
	}
	removeTemp(s.tempDir)
	return nil
}

// stopCore waits for the emulation goroutine to finish its current frame.
func (s *Session) stopCore() {
	if !s.run {
		return
	}
	close(s.stop)
	<-s.done
	s.run = false
}
