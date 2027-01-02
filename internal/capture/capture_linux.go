//go:build linux

// Package capture monitors the cursor position and evdev input events,
// forwarding them as MWB protocol packets when the cursor crosses a screen edge.
package capture

import (
	"encoding/binary"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lucky-verma/mwb-linux/internal/input"
	"github.com/lucky-verma/mwb-linux/internal/network"
	"github.com/lucky-verma/mwb-linux/internal/protocol"
)

const (
	evSyn = 0x00
	evKey = 0x01
	evRel = 0x02

	synReport = 0x00

	relX     = 0x00
	relY     = 0x01
	relWheel = 0x08

	// Cap remote mouse move packets to ~125 Hz (8ms) while coalescing REL_X+REL_Y
	// per EV_SYN and collapsing intermediate positions during Wi-Fi congestion.
	defaultMoveInterval = 8 * time.Millisecond

	inputEventSize = 24

	// Default remote screen dimensions — auto-detected from incoming packets
	defaultRemoteWidth  = 1920
	defaultRemoteHeight = 1080

	// Default scaling applied to raw evdev deltas. Approximates libinput's flat
	// profile (speed 0.766 → ~1.766, rounded to 2). Overridable via config.
	defaultAccelMultiplier = 2.0

	// NextMachine landing requests use MWB's 0-65535 absolute coordinate space.
	// A legitimate reclaim must land on the local edge that is physically shared
	// with the remote. The margin is intentionally broad enough for MWB's tiny
	// 2px jump plus rounding, but narrow enough to reject the opposite far edge.
	reclaimEdgeMargin = 8192

	// Land 50 pixels inside the local screen and 8% inside the remote desktop.
	entryClearance      = 50
	remoteEntryFraction = 5243
	rearmDistance       = 20
	remoteReturnMargin  = 32
)

type inputEvent struct {
	Sec   int64
	Usec  int64
	Type  uint16
	Code  uint16
	Value int32
}

// ScreenInfo holds screen dimensions.
type ScreenInfo struct {
	Width  int32
	Height int32
}

// Capturer monitors input and forwards events to the remote MWB host.
type Capturer struct {
	conn            *network.Conn
	screen          ScreenInfo
	active          bool   // true = cursor is on this machine
	edgeSide        string // "left" or "right"
	mu              sync.Mutex
	grabMu          sync.Mutex                 // serializes isolation changes; never held with mu
	setGrabFn       func(*os.File, bool) error // test seam; nil uses the real ioctl
	findDevicesFn   func() ([]string, error)   // test seam; nil scans /dev/input
	sendMouseFn     func(x, y, wheelDelta, flags int32)
	pointer         pointerPositioner // one persistent X11 connection for edge polling
	stopCh          chan struct{}
	moveCh          chan struct{}             // buffered(1): wakes moveSender to flush latest remote cursor pos
	wg              sync.WaitGroup            // tracks all goroutines for clean Stop()
	devices         map[string]*trackedDevice // open /dev/input/event* fds, keyed by path
	stopped         bool                      // set by Stop(); blocks new goroutines racing wg.Wait
	lastSwitch      time.Time                 // debounce outgoing switches
	switchSent      time.Time                 // when we last sent switch packets
	lastActivated   time.Time                 // when cursor last arrived on this machine
	lastRemoteMove  time.Time                 // when local evdev last moved the remote cursor
	pendingMove     bool                      // true when remoteX/remoteY has an unsent position
	pendingMoveX    int32                     // latest absolute wire X (0-65535)
	pendingMoveY    int32                     // latest absolute wire Y (0-65535)
	moveInterval    time.Duration             // minimum spacing between WM_MOUSEMOVE packets
	remoteX         int32                     // virtual cursor position on remote (pixels)
	remoteY         int32                     // virtual cursor position on remote (pixels)
	remoteW         int32                     // detected remote screen width
	remoteH         int32                     // detected remote screen height
	accelMult       float64                   // scaling applied to raw evdev deltas (config: accel_multiplier)
	edgeY           int32                     // Y position where cursor left local screen
	canSwitch       bool                      // true once cursor has been away from edge since activation
	canReturn       bool                      // true once cursor has moved away from the remote return edge
	hotkeyLeftCtrl  bool                      // tracks Left Ctrl state for hotkey detection
	hotkeyRightCtrl bool                      // tracks Right Ctrl state for hotkey detection
	hotkeyLeftAlt   bool                      // tracks Left Alt state for hotkey detection
	hotkeyRightAlt  bool                      // tracks Right Alt state for hotkey detection
	// OnActivated runs whenever this capturer transitions from remote control
	// back to local ownership, including its own virtual-edge return path.
	OnActivated func()
	// OnOwnershipChanged runs whenever cursor ownership switches between local
	// (active=true) and remote (active=false).
	OnOwnershipChanged func(active bool)
}

// trackedDevice is one open /dev/input/event* node.
type trackedDevice struct {
	file    *os.File
	grab    bool // keyboard or pointer: suppress it while the cursor is remote
	grabbed bool // whether the exclusive grab is currently held
}

// New creates a new input capturer.
// Nothing needs releasing here: grabs are owned by the previous Capturer's file
// descriptors, and the kernel dropped them when those descriptors closed.
func New(conn *network.Conn, screen ScreenInfo, edgeSide string) *Capturer {
	return &Capturer{
		conn:         conn,
		screen:       screen,
		active:       true,
		edgeSide:     edgeSide,
		stopCh:       make(chan struct{}),
		moveCh:       make(chan struct{}, 1),
		moveInterval: defaultMoveInterval,
		remoteW:      defaultRemoteWidth,
		remoteH:      defaultRemoteHeight,
		accelMult:    defaultAccelMultiplier,
		canSwitch:    false, // arm once cursor is observed away from the switch edge
	}
}

// SetActive sets whether this machine currently owns the cursor.
func (c *Capturer) SetActive(active bool) {
	c.mu.Lock()
	if c.active != active {
		slog.Info("cursor ownership changed", "active", active)
	}
	wasActive := c.active
	c.active = active
	shouldEnable := active && !wasActive
	onActivated := c.OnActivated
	onOwnershipChanged := c.OnOwnershipChanged
	if shouldEnable {
		c.switchSent = time.Time{}
		c.lastActivated = time.Now()
		c.pendingMove = false
		c.canSwitch = false // must move away from local edge before next outbound switch
		c.canReturn = false // must move away from remote edge before next return switch
	}
	c.mu.Unlock()
	// applyIsolation acquires c.mu internally — must be called after unlock.
	// Calling it under the lock caused a deadlock that froze all goroutines.
	if shouldEnable {
		c.recenter()
		c.applyIsolation()
		if onActivated != nil {
			onActivated()
		}
	}
	if wasActive != active && onOwnershipChanged != nil {
		onOwnershipChanged(active)
	}
}

// ReleaseForInboundMouse restores local ownership when the remote peer starts
// sending inbound mouse events (e.g. from the laptop's own mouse or trackpad)
// while local devices are still grabbed. Unlike SetActive(true), it does not
// recenter the cursor over the remote peer's incoming coordinates.
func (c *Capturer) ReleaseForInboundMouse() {
	c.mu.Lock()
	if c.active {
		c.mu.Unlock()
		return
	}
	if !c.switchSent.IsZero() && time.Since(c.switchSent) < 200*time.Millisecond {
		c.mu.Unlock()
		return
	}
	slog.Info("inbound mouse received from remote — releasing local input grab")
	c.active = true
	c.switchSent = time.Time{}
	c.lastActivated = time.Now()
	c.pendingMove = false
	c.canSwitch = false
	c.canReturn = false
	onActivated := c.OnActivated
	onOwnershipChanged := c.OnOwnershipChanged
	c.mu.Unlock()

	c.applyIsolation()
	if onActivated != nil {
		onActivated()
	}
	if onOwnershipChanged != nil {
		onOwnershipChanged(true)
	}
}

// IsActive returns true if cursor is on this machine.
func (c *Capturer) IsActive() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.active
}

// SafeEntryPosition returns a cursor position inside from the switch edge,
// safe to move to after MachineSwitched without immediately re-triggering the edge.
func (c *Capturer) SafeEntryPosition() (x, y int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	y = c.screen.Height / 2
	if c.remoteH > 0 {
		y = max(0, min(c.screen.Height-1, int32(int64(c.remoteY)*int64(c.screen.Height)/int64(c.remoteH))))
	}
	inset := entryInset(c.screen.Width)
	switch c.edgeSide {
	case "left":
		x = inset
	case "right":
		x = c.screen.Width - inset
	default:
		x = c.screen.Width / 2
	}
	return x, y
}

// recenter runs before releasing grabbed input on every local return path.
func (c *Capturer) recenter() {
	if c.pointer == nil {
		return
	}
	x, y := c.SafeEntryPosition()
	if err := c.pointer.MoveTo(x, y); err != nil {
		slog.Warn("could not recenter cursor before releasing input", "err", err)
	}
}

// entryInset bounds the shared edge clearance for narrow screens.
func entryInset(width int32) int32 {
	return max(1, min(int32(entryClearance), (width-1)/2))
}

func remoteEntryInset(width int32) int32 {
	return max(1, int32((int64(width)*remoteEntryFraction+32767)/65535))
}

// remoteEntryLocked keeps the initial wire landing and virtual cursor aligned.
func (c *Capturer) remoteEntryLocked() (pixel, wire int32) {
	pixel = remoteEntryInset(c.remoteW)
	if c.edgeSide == "left" {
		pixel = c.remoteW - pixel
	}
	wire = int32(int64(pixel) * 65535 / int64(c.remoteW))
	return
}

// AcceptsReclaim reports whether a remote NextMachine request is returning
// through the edge this Linux screen actually shares with the remote machine.
func (c *Capturer) AcceptsReclaim(requestX int32) bool {
	c.mu.Lock()
	edgeSide := c.edgeSide
	c.mu.Unlock()

	switch edgeSide {
	case "left":
		return requestX <= reclaimEdgeMargin
	case "right":
		return requestX >= 65535-reclaimEdgeMargin
	default:
		return true
	}
}

// AcceptsActivation reports whether a MachineSwitched notification should
// return local control. We only reject it during the brief post-switch bounce
// window or when the local mouse just hit the remote's *far* opposite edge
// (wrap-around protection). We intentionally do NOT require c.remoteX <= margin
// because open-loop cursor drift or using the remote laptop's own trackpad
// moves Windows' real cursor independently of c.remoteX.
func (c *Capturer) AcceptsActivation() bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.active {
		return true
	}
	if !c.switchSent.IsZero() && time.Since(c.switchSent) < 200*time.Millisecond {
		return false
	}

	remoteW := c.remoteW
	if remoteW <= 0 {
		remoteW = defaultRemoteWidth
	}

	// Only block wrap-around from the far opposite edge when local evdev was
	// actively driving the remote cursor there.
	if !c.lastRemoteMove.IsZero() && time.Since(c.lastRemoteMove) < 500*time.Millisecond {
		margin := min(int32(remoteReturnMargin), remoteEntryInset(remoteW)/2)
		switch c.edgeSide {
		case "left":
			if c.remoteX <= margin {
				return false
			}
		case "right":
			if c.remoteX >= remoteW-margin {
				return false
			}
		}
	}
	return true
}

// UpdateRemoteScreen detects remote screen dimensions from incoming Mouse packets.
// Called by the handler when we receive absolute mouse coordinates from the server.
func (c *Capturer) UpdateRemoteScreen(absX, absY int32) {
	// MWB absolute coords are 0-65535. We can't directly detect resolution from them.
	// But we can detect it from the Matrix/HeartbeatEx packets or config.
	// For now, this is a placeholder — resolution comes from config or is auto-detected.
}

// SetRemoteScreen sets the remote screen dimensions.
func (c *Capturer) SetRemoteScreen(w, h int32) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w > 0 && h > 0 && (w != c.remoteW || h != c.remoteH) {
		c.remoteW = w
		c.remoteH = h
		slog.Info("remote screen dimensions updated", "width", w, "height", h)
	}
}

// SetAccelMultiplier sets the scaling applied to raw evdev deltas before they
// move the remote cursor. Non-positive values are ignored so the default is
// never clobbered by an unset/invalid config value.
func (c *Capturer) SetAccelMultiplier(m float64) {
	if m <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.accelMult = m
	slog.Info("cursor acceleration multiplier set", "accel_multiplier", m)
}

// Stop signals the capturer to stop and waits for all goroutines to exit.
//
// Closing the device descriptors is what restores local input: the kernel drops
// every EVIOCGRAB held on a descriptor as it closes. There is deliberately no
// separate release step here, because a release step is something that can be
// skipped — which is exactly how the previous xinput-based teardown could leave
// the machine with no mouse and no keyboard.
func (c *Capturer) Stop() {
	close(c.stopCh)
	// Close all device fds to unblock any goroutines stuck in f.Read().
	// Without this, monitorDevice goroutines block indefinitely and accumulate
	// across reconnect cycles (35 devices × N reconnects = goroutine storm).
	c.mu.Lock()
	c.stopped = true
	for _, d := range c.devices {
		_ = d.file.Close()
	}
	c.devices = nil
	c.mu.Unlock()
	if c.pointer != nil {
		c.pointer.Close()
	}
	c.wg.Wait()
}

// Run starts edge detection polling and evdev monitoring.
// Validates all preconditions before starting any goroutines.
func (c *Capturer) Run() error {
	discover := c.findDevicesFn
	if discover == nil {
		discover = findInputDevices
	}
	devices, err := discover()
	if err != nil {
		return fmt.Errorf("find input devices: %w", err)
	}
	if c.pointer == nil {
		if isHyprland() {
			c.pointer, err = newHyprlandPointer()
			if err != nil {
				return fmt.Errorf("connect to Hyprland for cursor position: %w", err)
			}
			slog.Info("using Hyprland pointer positioner")
		} else {
			c.pointer, err = newX11Pointer(getDisplay())
			if err != nil {
				return fmt.Errorf("connect to X11 for cursor position: %w", err)
			}
			slog.Info("using X11 pointer positioner")
		}
	}
	slog.Info("found input devices", "count", len(devices))

	if c.moveCh == nil {
		c.moveCh = make(chan struct{}, 1)
	}
	if c.moveInterval == 0 {
		c.moveInterval = defaultMoveInterval
	}
	c.wg.Add(2)
	go func() {
		defer c.wg.Done()
		c.pollCursorEdge()
	}()
	go func() {
		defer c.wg.Done()
		c.moveSender()
	}()
	for _, d := range devices {
		c.addDevice(d)
	}
	c.mu.Lock()
	targets := 0
	for _, d := range c.devices {
		if d.grab {
			targets++
		}
	}
	c.mu.Unlock()
	slog.Info("classified input devices", "tracked", len(devices), "keyboards_and_pointers", targets)
	return nil
}

// addDevice opens, classifies and starts monitoring one device node. Devices
// that cannot be opened are skipped: /dev/input entries appear before udev has
// applied permissions, and a node can vanish between listing and opening.
func (c *Capturer) addDevice(path string) {
	c.mu.Lock()
	_, known := c.devices[path]
	stopped := c.stopped
	c.mu.Unlock()
	if known || stopped {
		return
	}

	// O_NONBLOCK is what makes Stop() able to finish. Opened blocking, the fd is
	// not registered with Go's poller, a parked read(2) is not interrupted by
	// Close(), and monitorDevice only returns once that device happens to emit
	// an event — which silent nodes (power buttons, audio-jack detect) never do.
	// Stop() then waits forever in wg.Wait(). Non-blocking fds go through the
	// poller, where Close() evicts pending reads, with no added input latency.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return
	}
	grabbable := isGrabTarget(f)

	c.mu.Lock()
	// Re-check under the lock: Stop() may have run, and a concurrent refresh
	// may have added this same path.
	if c.stopped {
		c.mu.Unlock()
		_ = f.Close()
		return
	}
	if _, dup := c.devices[path]; dup {
		c.mu.Unlock()
		_ = f.Close()
		return
	}
	if c.devices == nil {
		c.devices = make(map[string]*trackedDevice)
	}
	c.devices[path] = &trackedDevice{file: f, grab: grabbable}
	// wg.Add must happen under the same lock that guards c.stopped, otherwise
	// it can race an in-progress wg.Wait() in Stop().
	c.wg.Add(1)
	c.mu.Unlock()

	go func() {
		defer c.wg.Done()
		c.monitorDevice(path, f)
	}()
}

// refreshDevices brings the tracked set in line with what is actually present
// in /dev/input.
//
// Input devices come and go while mwb runs: wireless receivers re-enumerate on
// wake, hubs re-attach, users plug in a second mouse mid-session. A set captured
// once at startup goes stale, and an untracked device is neither forwarded nor
// grabbed — its motion would leak straight to the local display while the cursor
// is on the remote machine.
func (c *Capturer) refreshDevices() {
	discover := c.findDevicesFn
	if discover == nil {
		discover = findInputDevices
	}
	paths, err := discover()
	if err != nil {
		slog.Warn("rescan input devices", "err", err)
		return
	}
	live := make(map[string]struct{}, len(paths))
	for _, p := range paths {
		live[p] = struct{}{}
	}

	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	var gone []*os.File
	for path, d := range c.devices {
		_, ok := live[path]
		if ok {
			// A reconnected Bluetooth/USB device can reuse the exact same
			// /dev/input/eventN path. Compare the open fd against the current
			// path on disk so a stale fd is replaced instead of skipped.
			if openInfo, err1 := d.file.Stat(); err1 == nil {
				if diskInfo, err2 := os.Stat(path); err2 == nil && !os.SameFile(openInfo, diskInfo) {
					ok = false
				}
			}
		}
		if !ok {
			gone = append(gone, d.file)
			delete(c.devices, path)
		}
	}
	c.mu.Unlock()

	// Closing releases any grab the kernel still holds on the vanished node and
	// unblocks its monitorDevice goroutine.
	for _, f := range gone {
		_ = f.Close()
	}
	for _, p := range paths {
		c.addDevice(p)
	}
}

// pollCursorEdge checks the actual cursor position and triggers switches.
func (c *Capturer) pollCursorEdge() {
	slog.Info("edge polling started", "edge", c.edgeSide, "screenWidth", c.screen.Width)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()

	errCount := 0
	var lastRemoteScan time.Time
	for {
		select {
		case <-c.stopCh:
			return
		case <-ticker.C:
			if !c.IsActive() {
				// While controlling the remote machine, a Bluetooth mouse can
				// sleep/disconnect and reconnect on a new input node. Rescan
				// periodically so a reconnected device is immediately grabbed
				// instead of leaking local cursor motion while the keyboard
				// stays grabbed on the remote machine.
				if time.Since(lastRemoteScan) >= 150*time.Millisecond {
					lastRemoteScan = time.Now()
					c.applyIsolation()
				}
				continue
			}
			lastRemoteScan = time.Time{}
			c.mu.Lock()
			// canSwitch gate handles loop prevention — no time-based cooldown needed
			c.mu.Unlock()
			x, y, err := c.pointer.Position()
			if err != nil {
				errCount++
				if errCount <= 3 {
					slog.Warn("cursor position query failed", "err", err, "count", errCount)
				}
				continue
			}
			if errCount > 0 {
				errCount = 0
			}

			// Track whether cursor has been away from the edge since activation
			// This prevents loops: cursor must move inward first, then back to edge
			c.mu.Lock()
			edgeZone := int32(rearmDistance) // pixels from edge — must move this far inward to re-arm
			switch c.edgeSide {
			case "left":
				if x > edgeZone {
					c.canSwitch = true
				}
			case "right":
				if x < c.screen.Width-edgeZone {
					c.canSwitch = true
				}
			}
			canSwitch := c.canSwitch
			c.mu.Unlock()

			switched := false
			if canSwitch {
				switch c.edgeSide {
				case "left":
					if x <= 1 {
						switched = true
					}
				case "right":
					if x >= c.screen.Width-1 {
						switched = true
					}
				}
			}

			if switched {
				now := time.Now()
				if now.Sub(c.lastSwitch) < 100*time.Millisecond {
					continue
				}
				c.lastSwitch = now

				slog.Info("screen edge hit, switching to remote", "edge", c.edgeSide, "x", x, "y", y)

				// Map local Y to remote entry point (proportional)
				entryY := int32(float64(y) / float64(c.screen.Height) * 65535)

				c.mu.Lock()
				c.active = false
				c.switchSent = time.Now()
				c.edgeY = y
				// Use the same pixel position for the initial burst and motion.
				pixelX, entryX := c.remoteEntryLocked()
				c.remoteX = pixelX
				c.remoteY = int32(float64(y) / float64(c.screen.Height) * float64(c.remoteH))
				c.canReturn = false // must move away from return edge first
				onOwnershipChanged := c.OnOwnershipChanged
				c.mu.Unlock()

				// Suppress local input (synchronous — one ioctl per device)
				c.applyIsolation()
				if onOwnershipChanged != nil {
					onOwnershipChanged(false)
				}

				// Send mouse burst to the entry position on remote
				// Multiple packets help Windows MWB register the switch reliably
				conn := c.conn
				go func() {
					for i := 0; i < 5; i++ {
						mouse := &protocol.Packet{
							Type: protocol.Mouse,
							Src:  conn.MachineID,
							Des:  conn.RemoteID,
						}
						mouse.Mouse.X = entryX
						mouse.Mouse.Y = entryY
						mouse.Mouse.DwFlags = protocol.WM_MOUSEMOVE
						_ = conn.SendPacket(mouse)
						time.Sleep(5 * time.Millisecond)
					}
				}()
			}
		}
	}
}

var (
	displayOnce   sync.Once
	cachedDisplay string
)

// DetectDisplay finds the active X11 display and XAUTHORITY, caches the result,
// and sets XAUTHORITY in the process environment if missing.
// Detection order: DISPLAY env var → loginctl session query → X11 socket scan → ":0".
// Safe to call from multiple goroutines; detection runs exactly once.
func DetectDisplay() string {
	return getDisplay()
}

func getDisplay() string {
	displayOnce.Do(func() {
		detect()
	})
	return cachedDisplay
}

func detect() {

	// 1. Check environment variable (explicit override)
	d := os.Getenv("DISPLAY")

	// 2. Ask loginctl for the active graphical session's display
	if d == "" {
		d = detectDisplayFromLoginctl()
	}

	// 3. Scan X11 sockets as last resort
	if d == "" {
		d = detectDisplayFromSockets()
	}

	// 4. Final fallback
	if d == "" {
		d = ":0"
	}

	cachedDisplay = d
	// Set in process environment so all child commands (xrandr, xdotool, xclip) inherit it
	if err := os.Setenv("DISPLAY", d); err != nil {
		slog.Warn("failed to set DISPLAY env", "err", err)
	}
	slog.Info("X11 display detected", "display", d)

	// Also ensure XAUTHORITY is set — xdotool/xclip need it when running as root
	detectAndSetXauthority(d)
}

// detectDisplayFromLoginctl queries loginctl for an active X11 session.
func detectDisplayFromLoginctl() string {
	out, err := exec.Command("loginctl", "list-sessions", "--no-legend").Output()
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 1 {
			continue
		}
		sid := fields[0]
		display, err := exec.Command("loginctl", "show-session", sid, "-p", "Display", "--value").Output()
		if err != nil {
			continue
		}
		d := strings.TrimSpace(string(display))
		if d != "" {
			return d
		}
	}
	return ""
}

// detectDisplayFromSockets checks /tmp/.X11-unix/ for active X server sockets.
func detectDisplayFromSockets() string {
	entries, err := os.ReadDir("/tmp/.X11-unix")
	if err != nil {
		return ""
	}
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, "X") {
			return ":" + strings.TrimPrefix(name, "X")
		}
	}
	return ""
}

// detectAndSetXauthority finds the Xauthority file for the given display
// and sets XAUTHORITY in the process environment if not already set.
func detectAndSetXauthority(display string) {
	if os.Getenv("XAUTHORITY") != "" {
		return
	}
	// Common GDM/SDDM paths for UID 1000+ users
	entries, _ := os.ReadDir("/run/user")
	for _, e := range entries {
		// Try GDM path first, then generic .Xauthority
		candidates := []string{
			fmt.Sprintf("/run/user/%s/gdm/Xauthority", e.Name()),
			fmt.Sprintf("/run/user/%s/.Xauthority", e.Name()),
		}
		for _, path := range candidates {
			if _, err := os.Stat(path); err == nil {
				if err := os.Setenv("XAUTHORITY", path); err != nil {
					slog.Warn("failed to set XAUTHORITY env", "err", err)
				} else {
					slog.Info("XAUTHORITY auto-detected", "path", path)
				}
				return
			}
		}
	}
	// Try home directory fallback
	if home := os.Getenv("HOME"); home != "" {
		path := filepath.Join(home, ".Xauthority")
		if _, err := os.Stat(path); err == nil {
			if err := os.Setenv("XAUTHORITY", path); err != nil {
				slog.Warn("failed to set XAUTHORITY env", "err", err)
			} else {
				slog.Info("XAUTHORITY auto-detected", "path", path)
			}
		}
	}
}

// applyIsolation brings the kernel grabs in line with who currently owns the
// cursor: suppressed while the cursor is on the remote machine, live while it
// is local.
//
// Both switch directions land here from different goroutines — pollCursorEdge
// for outbound switches, the network handler via SetActive for returns. The
// desired state is re-derived from c.active *inside* grabMu rather than being
// passed in by the caller. That is what stops a late release belonging to a
// finished switch-back from landing after the grab for the next switch-out and
// leaving local input live while the cursor is on the remote machine, which
// produced a window of dual-cursor movement.
func (c *Capturer) applyIsolation() {
	c.grabMu.Lock()
	defer c.grabMu.Unlock()

	suppress := !c.IsActive()
	if suppress {
		// A device plugged in while the cursor was away still has to be grabbed.
		c.refreshDevices()
	}

	changed, total := c.setIsolation(suppress)
	if changed == 0 {
		return // already in the desired state
	}
	verb := "released"
	if suppress {
		verb = "grabbed"
	}
	slog.Info(verb+" local input devices", "count", changed, "of", total)
}

// setIsolation grabs or releases only the devices not already in that state and
// reports how many changed out of how many were eligible.
//
// Skipping devices already in the target state matters: re-grabbing a device
// this process already holds returns EBUSY, which would otherwise be logged as
// a failure and undercount the result.
func (c *Capturer) setIsolation(grab bool) (changed, total int) {
	c.mu.Lock()
	var pending []*trackedDevice
	for _, d := range c.devices {
		if !d.grab {
			continue
		}
		total++
		if d.grabbed != grab {
			pending = append(pending, d)
		}
	}
	c.mu.Unlock()

	apply := c.setGrabFn
	if apply == nil {
		apply = setGrab
	}
	for _, d := range pending {
		if err := apply(d.file, grab); err != nil {
			slog.Warn("set input isolation", "device", d.file.Name(), "grab", grab, "err", err)
			continue
		}
		c.mu.Lock()
		d.grabbed = grab
		c.mu.Unlock()
		changed++
	}
	return changed, total
}

func findInputDevices() ([]string, error) {
	entries, err := os.ReadDir("/dev/input")
	if err != nil {
		return nil, err
	}
	var devices []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "event") {
			devices = append(devices, filepath.Join("/dev/input", e.Name()))
		}
	}
	return devices, nil
}

func (c *Capturer) monitorDevice(path string, f *os.File) {
	defer func() {
		// Evict this fd from c.devices on exit (e.g. ENODEV when a Bluetooth
		// mouse sleeps/disconnects) so a reconnected device that reuses the
		// same /dev/input/eventN path is freshly opened and grabbed.
		c.mu.Lock()
		if d, ok := c.devices[path]; ok && d.file == f {
			delete(c.devices, path)
		}
		c.mu.Unlock()
		_ = f.Close()
	}()
	slog.Debug("monitoring device", "path", f.Name())
	buf := make([]byte, inputEventSize*32)
	for {
		select {
		case <-c.stopCh:
			return
		default:
		}

		n, err := f.Read(buf)
		if err != nil {
			return
		}

		for off := 0; off+inputEventSize <= n; off += inputEventSize {
			ev := parseEvent(buf[off : off+inputEventSize])
			if ev.Type == uint16(evAbsType) {
				c.mu.Lock()
				d := c.devices[f.Name()]
				recoverAbsolute := d != nil && d.grab && d.grabbed
				c.mu.Unlock()
				if !recoverAbsolute {
					continue
				}
			}
			c.handleEvent(ev)
		}
	}
}

func parseEvent(buf []byte) inputEvent {
	return inputEvent{
		Sec:   int64(binary.LittleEndian.Uint64(buf[0:8])),
		Usec:  int64(binary.LittleEndian.Uint64(buf[8:16])),
		Type:  binary.LittleEndian.Uint16(buf[16:18]),
		Code:  binary.LittleEndian.Uint16(buf[18:20]),
		Value: int32(binary.LittleEndian.Uint32(buf[20:24])),
	}
}

func (c *Capturer) handleEvent(ev inputEvent) {
	if c.IsActive() {
		return
	}
	// Suppress during switch grace period
	c.mu.Lock()
	grace := !c.switchSent.IsZero() && time.Since(c.switchSent) < 100*time.Millisecond
	c.mu.Unlock()
	if grace {
		return
	}

	switch ev.Type {
	case evSyn:
		if ev.Code == synReport {
			c.signalPendingMove()
		}
	case uint16(evAbsType):
		// Raw absolute movement cannot be forwarded. Return local control
		// explicitly without altering the normal mouse-switching paths.
		slog.Warn("absolute pointer forwarding is unsupported; restoring local input")
		c.SetActive(true)
	case evRel:
		c.handleRel(ev)
	case evKey:
		c.handleKey(ev)
	}
}

func (c *Capturer) signalPendingMove() {
	c.mu.Lock()
	hasPending := c.pendingMove && !c.active
	moveCh := c.moveCh
	c.mu.Unlock()
	if !hasPending || moveCh == nil {
		return
	}
	select {
	case moveCh <- struct{}{}:
	default:
	}
}

// moveSender flushes coalesced WM_MOUSEMOVE updates on its own goroutine so
// network latency never blocks evdev reads or holds c.mu. Intermediate moves
// arriving while a write is in flight or within moveInterval collapse into the
// latest cursor position.
func (c *Capturer) moveSender() {
	var lastSent time.Time
	for {
		select {
		case <-c.stopCh:
			return
		case <-c.moveCh:
		}

		for {
			c.mu.Lock()
			if c.active || !c.pendingMove {
				c.pendingMove = false
				c.mu.Unlock()
				break
			}
			interval := c.moveInterval
			c.mu.Unlock()

			if interval > 0 && !lastSent.IsZero() {
				if wait := interval - time.Since(lastSent); wait > 0 {
					timer := time.NewTimer(wait)
					select {
					case <-c.stopCh:
						timer.Stop()
						return
					case <-timer.C:
					}
				}
			}

			c.mu.Lock()
			if c.active || !c.pendingMove {
				c.pendingMove = false
				c.mu.Unlock()
				break
			}
			absX, absY := c.pendingMoveX, c.pendingMoveY
			c.pendingMove = false
			c.mu.Unlock()

			c.emitMouse(absX, absY, 0, protocol.WM_MOUSEMOVE)
			lastSent = time.Now()
		}
	}
}

// applyAcceleration scales raw evdev deltas by mult. The Windows side does no
// acceleration of its own (absolute positioning), so mult is the only
// cursor-speed control. Sub-pixel results are clamped to ±1 so slow movements
// still register and the cursor can always reach the return edge.
func applyAcceleration(delta int32, mult float64) int32 {
	scaled := float64(delta) * mult
	if scaled > 0 && scaled < 1 {
		return 1
	}
	if scaled < 0 && scaled > -1 {
		return -1
	}
	return int32(scaled)
}

func (c *Capturer) handleRel(ev inputEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()

	switch ev.Code {
	case relX:
		c.lastRemoteMove = time.Now()
		c.remoteX += applyAcceleration(ev.Value, c.accelMult)
		if c.remoteX < 0 {
			c.remoteX = 0
		}
		if c.remoteX > c.remoteW {
			c.remoteX = c.remoteW
		}
	case relY:
		c.lastRemoteMove = time.Now()
		c.remoteY += applyAcceleration(ev.Value, c.accelMult)
		if c.remoteY < 0 {
			c.remoteY = 0
		}
		if c.remoteY > c.remoteH {
			c.remoteY = c.remoteH
		}
	case relWheel:
		delta := ev.Value * 120
		c.mu.Unlock()
		c.emitMouse(0, 0, delta, protocol.WM_MOUSEWHEEL)
		c.mu.Lock()
		return
	default:
		return
	}

	// Like the local edge gate, require deliberate inward movement before return.
	// This prevents jitter/momentum from the initial switch from bouncing back.
	returnZone := remoteEntryInset(c.remoteW)
	switch c.edgeSide {
	case "left":
		if c.remoteX < c.remoteW-returnZone {
			c.canReturn = true
		}
	case "right":
		if c.remoteX > returnZone {
			c.canReturn = true
		}
	}

	// Check if virtual cursor hit the return edge (opposite of edgeSide)
	switchBack := false
	if c.canReturn {
		switch c.edgeSide {
		case "left":
			// We switched to remote via left edge, return via right edge of remote
			if c.remoteX >= c.remoteW-1 {
				switchBack = true
			}
		case "right":
			if c.remoteX <= 0 {
				switchBack = true
			}
		}
	}

	// Log virtual position periodically for debugging
	if c.remoteX%200 == 0 || switchBack {
		slog.Debug("virtual cursor", "x", c.remoteX, "y", c.remoteY, "switchBack", switchBack)
	}

	if switchBack {
		remY := c.remoteY
		slog.Info("remote edge hit — switching back to Ubuntu", "remoteX", c.remoteX, "remoteY", remY)
		c.active = true
		c.pendingMove = false
		onActivated := c.OnActivated
		onOwnershipChanged := c.OnOwnershipChanged
		c.switchSent = time.Time{}
		c.lastActivated = time.Now()
		c.canSwitch = false // block re-trigger until cursor moves away from edge
		c.mu.Unlock()

		// Move cursor away from edge SYNCHRONOUSLY before releasing the grab.
		// Ordering is load-bearing: release first and in-flight physical mouse
		// motion drives the cursor straight back into the edge, bouncing the
		// switch. Move first, then hand input back.
		c.recenter()

		c.applyIsolation()
		if onActivated != nil {
			onActivated()
		}
		if onOwnershipChanged != nil {
			onOwnershipChanged(true)
		}
		c.mu.Lock()
		return
	}

	// Record latest absolute mouse position to be flushed on EV_SYN by
	// moveSender() without holding c.mu during network I/O.
	absX := int32(float64(c.remoteX) / float64(c.remoteW) * 65535)
	absY := int32(float64(c.remoteY) / float64(c.remoteH) * 65535)
	c.pendingMove = true
	c.pendingMoveX = absX
	c.pendingMoveY = absY
}

func (c *Capturer) handleKey(ev inputEvent) {
	// Track Left/Right Ctrl (29, 97) and Left/Right Alt (56, 100) under c.mu.
	// Use ev.Value != 0 so key auto-repeat (Value == 2) keeps the modifier held.
	var forceReturn bool
	var releaseVKs []int32
	c.mu.Lock()
	switch ev.Code {
	case input.KEY_LEFTCTRL:
		c.hotkeyLeftCtrl = ev.Value != 0
	case input.KEY_RIGHTCTRL:
		c.hotkeyRightCtrl = ev.Value != 0
	case input.KEY_LEFTALT:
		c.hotkeyLeftAlt = ev.Value != 0
	case input.KEY_RIGHTALT:
		c.hotkeyRightAlt = ev.Value != 0
	}
	ctrlHeld := c.hotkeyLeftCtrl || c.hotkeyRightCtrl
	altHeld := c.hotkeyLeftAlt || c.hotkeyRightAlt
	// Ctrl+Alt+Right = force control back to this PC.
	if ev.Code == input.KEY_RIGHT && ev.Value == 1 && ctrlHeld && altHeld && !c.active {
		forceReturn = true
		if c.hotkeyLeftCtrl {
			releaseVKs = append(releaseVKs, 0xA2) // VK_LCONTROL
		}
		if c.hotkeyRightCtrl {
			releaseVKs = append(releaseVKs, 0xA3) // VK_RCONTROL
		}
		if c.hotkeyLeftAlt {
			releaseVKs = append(releaseVKs, 0xA4) // VK_LMENU
		}
		if c.hotkeyRightAlt {
			releaseVKs = append(releaseVKs, 0xA5) // VK_RMENU
		}
		c.hotkeyLeftCtrl = false
		c.hotkeyRightCtrl = false
		c.hotkeyLeftAlt = false
		c.hotkeyRightAlt = false
	}
	c.mu.Unlock()

	if forceReturn {
		slog.Info("hotkey Ctrl+Alt+Right: forcing control back to local PC")
		// Release modifiers already forwarded to Windows so they don't stick.
		if c.conn != nil {
			for _, vk := range releaseVKs {
				pkt := &protocol.Packet{
					Type: protocol.Keyboard,
					Src:  c.conn.MachineID,
					Des:  c.conn.RemoteID,
				}
				pkt.Keyboard.WVk = vk
				pkt.Keyboard.DwFlags = protocol.LLKHF_UP
				_ = c.conn.SendPacket(pkt)
			}
		}
		c.SetActive(true)
		return
	}

	// Mouse buttons
	if ev.Code >= 0x110 && ev.Code <= 0x112 {
		if !c.IsActive() {
			var flags int32
			switch ev.Code {
			case input.BTN_LEFT:
				switch ev.Value {
				case 1:
					flags = protocol.WM_LBUTTONDOWN
				case 0:
					flags = protocol.WM_LBUTTONUP
				default:
					return
				}
			case input.BTN_RIGHT:
				switch ev.Value {
				case 1:
					flags = protocol.WM_RBUTTONDOWN
				case 0:
					flags = protocol.WM_RBUTTONUP
				default:
					return
				}
			case input.BTN_MIDDLE:
				switch ev.Value {
				case 1:
					flags = protocol.WM_MBUTTONDOWN
				case 0:
					flags = protocol.WM_MBUTTONUP
				default:
					return
				}
			}
			// Use current virtual cursor position so clicks register at the
			// correct location on Windows, not always at top-left (0,0).
			c.mu.Lock()
			absX := int32(float64(c.remoteX) / float64(c.remoteW) * 65535)
			absY := int32(float64(c.remoteY) / float64(c.remoteH) * 65535)
			c.pendingMove = false
			c.mu.Unlock()
			c.emitMouse(absX, absY, 0, flags)
		}
		return
	}

	// Keyboard
	if c.IsActive() {
		return
	}

	vk, ok := input.KeyCodeToVK(ev.Code)
	if !ok {
		return
	}

	// evdev value: 1 = press, 2 = auto-repeat, 0 = release. Forward repeats as
	// keydowns — an injected key does not auto-repeat on Windows, so a held key
	// only repeats if we resend the press (mirrors MWB's own keyboard hook,
	// which emits a WM_KEYDOWN per hardware repeat).
	var dwFlags int32
	if ev.Value == 0 {
		dwFlags = protocol.LLKHF_UP
	}

	if c.conn == nil {
		return
	}
	pkt := &protocol.Packet{
		Type: protocol.Keyboard,
		Src:  c.conn.MachineID,
		Des:  c.conn.RemoteID,
	}
	pkt.Keyboard.WVk = vk
	pkt.Keyboard.DwFlags = dwFlags

	if err := c.conn.SendPacket(pkt); err != nil {
		slog.Debug("send keyboard failed", "err", err)
	}
}

func (c *Capturer) emitMouse(x, y, wheelDelta, flags int32) {
	if c.sendMouseFn != nil {
		c.sendMouseFn(x, y, wheelDelta, flags)
		return
	}
	c.sendMouse(x, y, wheelDelta, flags)
}

func (c *Capturer) sendMouse(x, y, wheelDelta, flags int32) {
	if c.conn == nil {
		return
	}
	pkt := &protocol.Packet{
		Type: protocol.Mouse,
		Src:  c.conn.MachineID,
		Des:  c.conn.RemoteID,
	}
	pkt.Mouse.X = x
	pkt.Mouse.Y = y
	pkt.Mouse.WheelDelta = wheelDelta
	pkt.Mouse.DwFlags = flags

	if err := c.conn.SendPacket(pkt); err != nil {
		slog.Debug("send mouse failed", "err", err)
	}
}
