// Command kbdbacklight controls the ASUS ROG Flow X13 keyboard backlight and
// dims it when the session goes idle.
//
// Preferred path: /sys/class/leds/asus::kbd_backlight when hid-asus registers
// the LED class device (current 6.12.117 kernels do). Writes go straight to the
// brightness attribute.
//
// Fallback: on earlier 6.12.y kernels hid-asus probes the keyboard's feature
// report 0x5a, gets -EOVERFLOW back, and returns early — before registering
// asus::kbd_backlight and before initialising the two LED endpoints (0x5d,
// 0x5e). A brightness report sent while those endpoints are dormant is silently
// dropped by the firmware, so the fallback discovers the keyboard's HID
// collection at runtime and replays the driver's own init sequence before every
// level change.
//
// Automatic dimming subscribes to the idle plugin's Watch stream, so a session
// running a fullscreen video does not get its backlight switched off.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"connectrpc.com/connect"
	"dotfilesd/plugin"
	dotfilesdv1 "dotfilesd/proto/dotfilesd/v1/dotfilesdv1"
	dotfilesdv1connect "dotfilesd/proto/dotfilesd/v1/dotfilesdv1/dotfilesdv1connect"
	idlepb "plugins/idle/proto/idle"
	"plugins/idle/proto/idle/idleconnect"
	pb "plugins/kbdbacklight/proto/kbdbacklight"
	"plugins/kbdbacklight/proto/kbdbacklight/kbdbacklightconnect"
)

const (
	// maxLevel is the hardware range, matching hid-asus' cdev.max_brightness.
	maxLevel = 3

	// Report IDs the driver touches. 0x5d and 0x5e are the LED endpoints that
	// hid-asus never initialises on kernels where its probe fails.
	kbdReportID  = 0x5A
	ledReportID1 = 0x5D
	ledReportID2 = 0x5E

	// The kernel's LED class device, preferred whenever hid-asus registers it.
	sysfsLEDDir     = "/sys/class/leds/asus::kbd_backlight"
	sysfsBrightness = sysfsLEDDir + "/brightness"

	// HID fallback. The four N-KEY collections share this prefix, but their HID
	// minor numbers are assigned dynamically at boot, so discovery scans for
	// them instead of hardcoding an id. The collection owning the backlight is
	// the one hid-asus bound to the asus driver; it is identified by the LED's
	// device symlink when present, else by input0 (the keyboard collection).
	kbdHIDPrefix  = "0003:0B05:19B6."
	hidDevicesDir = "/sys/bus/hid/devices"
	hidDriverDir  = "/sys/bus/hid/drivers/asus"

	// _IOWR('H', 0x06, len) — HIDIOCSFEATURE. Computed rather than hardcoded.
	hidiocSFeatureBase = (2 | 1) << 30 // _IOC_READ | _IOC_WRITE
	hidiocSFeatureNr   = 0x06
	hidiocSFeatureType = 'H'

	minDimTimeout   = 60
	configDirName   = "dotfilesd"
	configFileName  = "kbdbacklight.json"
	daemonURL       = "http://127.0.0.1:9105"
	discoverTimeout = 60 * time.Second
)

// handshake is asus_kbd_init()'s payload: the ASCII string "ASUS Tech.Inc."
// plus a trailing NUL. A var rather than a const because []byte literals are
// not constant expressions.
var handshake = []byte{
	0x41, 0x53, 0x55, 0x53, 0x20, 0x54, 0x65, 0x63,
	0x68, 0x2e, 0x49, 0x6e, 0x63, 0x2e, 0x00,
}

// DimConfig is the on-disk form of pb.DimConfig. Kept separate so an absent or
// partial file does not produce a zero-value proto with confusing semantics.
type DimConfig struct {
	TimeoutSeconds    int64 `json:"timeout_seconds"`
	Enabled           bool  `json:"enabled"`
	RespectFullscreen bool  `json:"respect_fullscreen"`
}

// defaultConfig applies the behaviour the user asked for: five minutes of
// silence dims the keyboard, but a fullscreen window suppresses that.
func defaultConfig() DimConfig {
	return DimConfig{
		TimeoutSeconds:    300,
		Enabled:           true,
		RespectFullscreen: true,
	}
}

type service struct {
	mu      sync.Mutex
	level   int32 // what the hardware is set to right now
	restore int32 // what to go back to when input resumes

	dimEnabled bool
	dimmed     bool

	config     DimConfig
	driver     pb.BacklightDriver
	driverNote string

	// idleClient is set by the background worker once the idle plugin has
	// been located. Nil until then, in which case dimming is skipped.
	idleMu     sync.RWMutex
	idleClient idleconnect.IdleServiceClient
}

// ------------------------------------------------------------- hardware ---

// hardwareLevel reads the LED's current brightness from sysfs. ok is false when
// the LED class device is absent, unreadable, or holds an out-of-range value —
// e.g. on kernels where only the HID fallback applies and no state is readable.
func hardwareLevel() (int32, bool) {
	data, err := os.ReadFile(sysfsBrightness)
	if err != nil {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || n < 0 || n > maxLevel {
		return 0, false
	}
	return int32(n), true
}

// readSysfsLevel reads the current brightness from the LED class device.
func readSysfsLevel() (int32, error) {
	data, err := os.ReadFile(sysfsBrightness)
	if err != nil {
		return 0, err
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, fmt.Errorf("parse %s: %w", sysfsBrightness, err)
	}
	if n < 0 {
		n = 0
	}
	if n > maxLevel {
		n = maxLevel
	}
	return int32(n), nil
}

// writeSysfs writes level to the LED class device. present is false when the
// kernel does not expose asus::kbd_backlight (the HID fallback then applies);
// err is the real failure when the node exists but cannot be written.
func writeSysfs(level int32) (present bool, err error) {
	if _, statErr := os.Stat(sysfsBrightness); statErr != nil {
		if os.IsNotExist(statErr) {
			return false, nil
		}
		return true, statErr
	}
	if writeErr := os.WriteFile(sysfsBrightness, []byte(strconv.Itoa(int(level))+"\n"), 0o644); writeErr != nil {
		return true, fmt.Errorf("write %s: %w", sysfsBrightness, writeErr)
	}
	return true, nil
}

// hidrawNode returns the hidraw node name (e.g. "hidraw3") under dir, or "".
func hidrawNode(dir string) string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "hidraw") {
			return e.Name()
		}
	}
	return ""
}

// hidrawPath discovers the N-KEY collection owning the backlight endpoint and
// resolves its /dev/hidrawN node. HID minor numbers are assigned dynamically at
// boot, so never hardcode an id: scan the devices bound to the asus driver,
// prefer the one the LED's device symlink points at, then the keyboard
// collection (input0), then the first candidate in sorted order.
func hidrawPath() (deviceID, path string, err error) {
	ledID := ""
	if link, linkErr := os.Readlink(filepath.Join(sysfsLEDDir, "device")); linkErr == nil {
		ledID = filepath.Base(filepath.Clean(link))
	}

	entries, err := os.ReadDir(hidDevicesDir)
	if err != nil {
		return "", "", fmt.Errorf("read %s: %w", hidDevicesDir, err)
	}
	type candidate struct {
		id, phys, node string
	}
	var found []string
	var candidates []candidate
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), kbdHIDPrefix) {
			continue
		}
		found = append(found, e.Name())

		driverLink, linkErr := os.Readlink(filepath.Join(hidDevicesDir, e.Name(), "driver"))
		if linkErr != nil || filepath.Base(driverLink) != "asus" {
			continue
		}
		node := hidrawNode(filepath.Join(hidDevicesDir, e.Name(), "hidraw"))
		if node == "" {
			// Some kernels expose the hidraw symlink only under the driver dir.
			node = hidrawNode(filepath.Join(hidDriverDir, e.Name(), "hidraw"))
		}
		if node == "" {
			continue
		}
		phys := ""
		if data, readErr := os.ReadFile(filepath.Join(hidDevicesDir, e.Name(), "uevent")); readErr == nil {
			for _, line := range strings.Split(string(data), "\n") {
				if strings.HasPrefix(line, "HID_PHYS=") {
					phys = strings.TrimPrefix(line, "HID_PHYS=")
				}
			}
		}
		candidates = append(candidates, candidate{e.Name(), phys, node})
	}
	if len(candidates) == 0 {
		if len(found) == 0 {
			return "", "", fmt.Errorf("no %s* HID devices under %s", kbdHIDPrefix, hidDevicesDir)
		}
		return "", "", fmt.Errorf("no %s* HID device bound to the asus driver has a hidraw node (found: %s)",
			kbdHIDPrefix, strings.Join(found, ", "))
	}

	chosen := candidates[0]
	picked := false
	if ledID != "" {
		for _, c := range candidates {
			if c.id == ledID {
				chosen = c
				picked = true
				break
			}
		}
	}
	if !picked {
		for _, c := range candidates {
			if strings.HasSuffix(c.phys, "/input0") {
				chosen = c
				break
			}
		}
	}
	return chosen.id, filepath.Join("/dev", chosen.node), nil
}

// setFeature issues one HIDIOCSFEATURE on an open hidraw fd. Feature reports,
// not output reports: the keyboard firmware only answers the control-transport
// feature path, which is exactly what hid-asus' asus_kbd_set_report() uses.
func setFeature(fd int, report []byte) error {
	req := uintptr(hidiocSFeatureBase) |
		uintptr(hidiocSFeatureType)<<8 |
		uintptr(hidiocSFeatureNr) |
		uintptr(len(report))<<16

	buf := make([]byte, len(report))
	copy(buf, report)
	if _, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), req, uintptr(unsafe.Pointer(&buf[0]))); errno != 0 {
		return fmt.Errorf("HIDIOCSFEATURE(% x): %w", report, errno)
	}
	return nil
}

// writeHID performs the full init sequence and then sets the level through the
// discovered hidraw node.
//
// The three handshakes are not defensive padding: on kernels where hid-asus
// returns early it never initialises 0x5d and 0x5e, and the firmware drops a
// brightness report while those LED endpoints are dormant. The handshakes are
// idempotent and cost three USB control transfers, which is cheaper than
// tracking when the keyboard was last reset independently of us.
func writeHID(level int32) (note string, err error) {
	deviceID, path, err := hidrawPath()
	if err != nil {
		return "", err
	}
	fd, err := syscall.Open(path, syscall.O_WRONLY, 0)
	if err != nil {
		return "", fmt.Errorf("open %s (%s): %w", path, deviceID, err)
	}
	defer syscall.Close(fd)

	for _, reportID := range []byte{kbdReportID, ledReportID1, ledReportID2} {
		report := append([]byte{reportID}, handshake...)
		if err := setFeature(fd, report); err != nil {
			return "", fmt.Errorf("handshake 0x%02x on %s (%s): %w", reportID, path, deviceID, err)
		}
	}
	if err := setFeature(fd, []byte{kbdReportID, 0xba, 0xc5, 0xc4, byte(level)}); err != nil {
		return "", fmt.Errorf("brightness on %s (%s): %w", path, deviceID, err)
	}
	return fmt.Sprintf("hidraw %s (%s)", path, deviceID), nil
}

// writeLevel applies level, preferring the LED class device and falling back to
// HID feature reports. It returns the driver identity to report.
func (s *service) writeLevel(level int32) (pb.BacklightDriver, string, error) {
	present, sysErr := writeSysfs(level)
	if present && sysErr == nil {
		return pb.BacklightDriver_BACKLIGHT_DRIVER_SYSFS, sysfsLEDDir, nil
	}

	// Fall back to HID. If the LED exists but its write failed (typically a
	// missing udev rule), still try hidraw: it has its own permission rule and
	// may work. Report both errors when neither path succeeds.
	hidNote, hidErr := writeHID(level)
	if hidErr == nil {
		if present {
			hidNote += fmt.Sprintf("; sysfs write failed: %v", sysErr)
		}
		return pb.BacklightDriver_BACKLIGHT_DRIVER_HID, hidNote, nil
	}
	if present {
		err := fmt.Errorf("sysfs: %v; HID fallback: %v", sysErr, hidErr)
		return pb.BacklightDriver_BACKLIGHT_DRIVER_UNAVAILABLE, err.Error(), err
	}
	return pb.BacklightDriver_BACKLIGHT_DRIVER_UNAVAILABLE, hidErr.Error(), hidErr
}

// apply clamps, remembers if asked, writes to the hardware, and updates state.
func (s *service) apply(level int32, remember bool) (int32, error) {
	if level < 0 {
		level = 0
	}
	if level > maxLevel {
		level = maxLevel
	}

	driver, note, err := s.writeLevel(level)
	s.mu.Lock()
	s.driver = driver
	s.driverNote = note
	s.mu.Unlock()
	if err != nil {
		return level, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.level = level
	if remember && level > 0 {
		s.restore = level
	}
	s.persistLocked()
	return level, nil
}

// ---------------------------------------------------------------- config ---

func (s *service) configFile() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(base, configDirName, configFileName)
}

func (s *service) loadConfig() DimConfig {
	cfg := defaultConfig()
	data, err := os.ReadFile(s.configFile())
	if err != nil {
		return cfg
	}
	// Start from defaults so a partial file still yields sane values, then
	// overlay whatever the file actually sets.
	if err := json.Unmarshal(data, &cfg); err != nil {
		return defaultConfig()
	}
	if cfg.TimeoutSeconds < 0 {
		cfg.TimeoutSeconds = defaultConfig().TimeoutSeconds
	}
	if cfg.TimeoutSeconds > 0 && cfg.TimeoutSeconds < minDimTimeout {
		cfg.TimeoutSeconds = minDimTimeout
	}
	return cfg
}

func (s *service) saveConfig(cfg DimConfig) error {
	path := s.configFile()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// syncHardware adopts the live sysfs level when an external actor changed it
// (Plasma PowerDevil → UPower → hid-asus, or asusctl). Reads sysfs before
// taking the lock; adoptHardwareLocked does the state update.
func (s *service) syncHardware() {
	level, ok := hardwareLevel()
	if !ok {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.adoptHardwareLocked(level)
}

// adoptHardwareLocked makes level the cached hardware state. A changed,
// non-zero level while not auto-dimmed is also the user's preferred brightness,
// so it becomes restore and is persisted. Level 0 is ambiguous (the user turned
// it off, or auto-dim did), so restore is left alone. Called with s.mu held.
func (s *service) adoptHardwareLocked(level int32) {
	if level == s.level {
		return
	}
	s.level = level
	if level > 0 && !s.dimmed && s.restore != level {
		s.restore = level
		s.persistLocked()
	}
}

// restoreLevel is the level to return to after dimming.
func (s *service) restoreLevel() int32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.restore <= 0 {
		return 1
	}
	return s.restore
}

// persistLocked keeps a minimal on-disk record of the level so it survives a
// reboot. Called with the mutex held.
func (s *service) persistLocked() {
	path := filepath.Join(s.configFile() + ".level")
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(int(s.restore))+"\n"), 0o644); err == nil {
		_ = os.Rename(tmp, path)
	}
}

// -------------------------------------------------------------------- RPC ---

func (s *service) snapshotState() *pb.BacklightState {
	s.mu.Lock()
	defer s.mu.Unlock()
	restore := s.restore
	if restore <= 0 {
		restore = s.level
	}
	return &pb.BacklightState{
		Level:        s.level,
		MaxLevel:     maxLevel,
		Driver:       s.driver,
		DriverDetail: s.driverNote,
		RestoreLevel: restore,
	}
}

func (s *service) dimState() pb.DimState {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dimEnabled {
		return pb.DimState_DIM_STATE_DISABLED
	}
	if s.dimmed {
		return pb.DimState_DIM_STATE_DIMMED
	}
	return pb.DimState_DIM_STATE_BRIGHT
}

func (s *service) GetState(ctx context.Context, _ *connect.Request[pb.GetStateRequest]) (*connect.Response[pb.GetStateResponse], error) {
	s.syncHardware()
	pc := plugin.ExtractContext(ctx)
	s.mu.Lock()
	timeout := s.config.TimeoutSeconds
	s.mu.Unlock()

	resp := &pb.GetStateResponse{
		Backlight:         s.snapshotState(),
		Dim:               s.dimState(),
		DimTimeoutSeconds: timeout,
	}
	if pc != nil && pc.RenderOutput() {
		fmt.Fprintf(pc.Stdout(), "level:        %d/%d\n", resp.Backlight.Level, resp.Backlight.MaxLevel)
		fmt.Fprintf(pc.Stdout(), "restore:      %d\n", resp.Backlight.RestoreLevel)
		fmt.Fprintf(pc.Stdout(), "driver:       %s (%s)\n", resp.Backlight.Driver, resp.Backlight.DriverDetail)
		fmt.Fprintf(pc.Stdout(), "dim:          %s\n", resp.Dim)
		if resp.DimTimeoutSeconds > 0 {
			fmt.Fprintf(pc.Stdout(), "dim timeout:  %ds\n", resp.DimTimeoutSeconds)
		}
	}
	return connect.NewResponse(resp), nil
}

func (s *service) SetLevel(ctx context.Context, req *connect.Request[pb.SetLevelRequest]) (*connect.Response[pb.SetLevelResponse], error) {
	// Default (keep_restore unset) records the new level as the restore
	// level: a manual brightness change is an explicit preference.
	level, err := s.apply(req.Msg.Level, !req.Msg.KeepRestore)
	if err != nil {
		return connect.NewResponse(&pb.SetLevelResponse{
			Success: false, Message: err.Error(), Backlight: s.snapshotState(),
		}), nil
	}
	return connect.NewResponse(&pb.SetLevelResponse{
		Success: true, Message: fmt.Sprintf("level %d", level), Backlight: s.snapshotState(),
	}), nil
}

func (s *service) StepLevel(ctx context.Context, req *connect.Request[pb.StepLevelRequest]) (*connect.Response[pb.StepLevelResponse], error) {
	s.syncHardware()
	current := s.snapshotState()
	next := current.Level + req.Msg.Delta
	if current.Level == 0 && req.Msg.Delta > 0 {
		// From off, any brightening goes to 1 rather than staying dark.
		next = 1
	}
	level, err := s.apply(next, !req.Msg.KeepRestore)
	if err != nil {
		return connect.NewResponse(&pb.StepLevelResponse{
			Success: false, Message: err.Error(), Backlight: s.snapshotState(),
		}), nil
	}
	return connect.NewResponse(&pb.StepLevelResponse{
		Success: true, Message: fmt.Sprintf("level %d", level), Backlight: s.snapshotState(),
	}), nil
}

func (s *service) Toggle(ctx context.Context, _ *connect.Request[pb.ToggleRequest]) (*connect.Response[pb.ToggleResponse], error) {
	s.syncHardware()
	cur := s.snapshotState()
	var next int32
	if cur.Level > 0 {
		next = 0
	} else {
		next = s.restoreLevel()
	}
	level, err := s.apply(next, false)
	if err != nil {
		return connect.NewResponse(&pb.ToggleResponse{
			Success: false, Message: err.Error(), Backlight: s.snapshotState(),
		}), nil
	}
	return connect.NewResponse(&pb.ToggleResponse{
		Success: true, Message: fmt.Sprintf("level %d", level), Backlight: s.snapshotState(),
	}), nil
}

func (s *service) GetConfig(ctx context.Context, _ *connect.Request[pb.GetConfigRequest]) (*connect.Response[pb.GetConfigResponse], error) {
	pc := plugin.ExtractContext(ctx)
	s.mu.Lock()
	cfg := s.config
	s.mu.Unlock()

	resp := &pb.GetConfigResponse{
		Config: &pb.DimConfig{
			TimeoutSeconds:    cfg.TimeoutSeconds,
			Enabled:           cfg.Enabled,
			RespectFullscreen: cfg.RespectFullscreen,
		},
		ConfigPath: s.configFile(),
	}
	if pc != nil && pc.RenderOutput() {
		state := "disabled"
		if resp.Config.Enabled {
			state = fmt.Sprintf("%ds", resp.Config.TimeoutSeconds)
		}
		fmt.Fprintf(pc.Stdout(), "enabled:            %v (%s)\n", resp.Config.Enabled, state)
		fmt.Fprintf(pc.Stdout(), "respect_fullscreen: %v\n", resp.Config.RespectFullscreen)
		fmt.Fprintf(pc.Stdout(), "config:             %s\n", resp.ConfigPath)
	}
	return connect.NewResponse(resp), nil
}

func (s *service) SetConfig(ctx context.Context, req *connect.Request[pb.SetConfigRequest]) (*connect.Response[pb.SetConfigResponse], error) {
	c := req.Msg.GetConfig()
	if c == nil {
		return connect.NewResponse(&pb.SetConfigResponse{
			Success: false,
			Message: "config is required; read GetConfig, modify, and send it back in full",
		}), nil
	}
	// Replace semantics, per the proto: every field is applied verbatim. proto3
	// cannot distinguish an unset bool from false, so a partial update would be
	// silently ambiguous — hence "send the whole thing".
	if c.TimeoutSeconds != 0 && c.TimeoutSeconds < minDimTimeout {
		return connect.NewResponse(&pb.SetConfigResponse{
			Success: false,
			Message: fmt.Sprintf("timeout_seconds must be 0 (off) or at least %d, got %d",
				minDimTimeout, c.TimeoutSeconds),
		}), nil
	}

	cfg := DimConfig{
		TimeoutSeconds:    c.TimeoutSeconds,
		Enabled:           c.Enabled,
		RespectFullscreen: c.RespectFullscreen,
	}
	if cfg.TimeoutSeconds < 0 {
		cfg.TimeoutSeconds = 0
	}

	s.mu.Lock()
	if err := s.saveConfig(cfg); err != nil {
		s.mu.Unlock()
		return connect.NewResponse(&pb.SetConfigResponse{Success: false, Message: err.Error()}), nil
	}
	s.config = cfg
	s.dimEnabled = cfg.Enabled && cfg.TimeoutSeconds > 0
	// Turning dimming off while currently dimmed should hand the backlight
	// back to the user rather than leaving it dark.
	if !s.dimEnabled && s.dimmed {
		s.dimmed = false
		restore := s.restore
		s.mu.Unlock()
		if _, err := s.apply(restore, false); err != nil && plugin.ExtractContext(ctx) != nil {
			plugin.ExtractContext(ctx).Log().Warn("KbdBacklight.SetConfig",
				"reason", "restore after disabling dim failed", "error", err)
		}
	} else {
		s.mu.Unlock()
	}

	return connect.NewResponse(&pb.SetConfigResponse{
		Success: true,
		Message: "saved to " + s.configFile(),
		Config: &pb.DimConfig{
			TimeoutSeconds:    cfg.TimeoutSeconds,
			Enabled:           cfg.Enabled,
			RespectFullscreen: cfg.RespectFullscreen,
		},
	}), nil
}

// ------------------------------------------------------------------ idle ---

func (s *service) idle() idleconnect.IdleServiceClient {
	s.idleMu.RLock()
	defer s.idleMu.RUnlock()
	return s.idleClient
}

// setDimmed turns the backlight off or back on, without clobbering the user's
// chosen level.
func (s *service) setDimmed(pc plugin.Context, dimmed bool, reason string) {
	s.mu.Lock()
	if s.dimmed == dimmed {
		s.mu.Unlock()
		return
	}
	// Before dimming, pick up any external sysfs change (Plasma PowerDevil /
	// UPower / asusctl) so it becomes the restore level and auto-dim brings
	// the current user brightness back on input. While already dimmed the LED
	// reads 0 from our own write, so don't sync the restore away.
	if !s.dimmed {
		if level, ok := hardwareLevel(); ok {
			s.adoptHardwareLocked(level)
		}
	}
	s.dimmed = dimmed
	restore := s.restore
	s.mu.Unlock()

	target := restore
	if dimmed {
		target = 0
	}
	if _, err := s.apply(target, false); err != nil {
		if pc != nil {
			pc.Log().Warn("KbdBacklight.dim", "reason", reason, "error", err)
		}
		return
	}
	if pc != nil {
		pc.Log().Info("KbdBacklight.dim",
			"dimmed", dimmed, "reason", reason, "level", target)
	}
}

// watchIdle consumes the idle plugin's stream and applies dimming. It returns
// when the stream ends; the caller restarts it.
func (s *service) watchIdle(ctx context.Context, pc plugin.Context) {
	client := s.idle()
	if client == nil {
		return
	}
	s.mu.Lock()
	threshold := s.config.TimeoutSeconds
	respect := s.config.RespectFullscreen
	s.mu.Unlock()
	if threshold <= 0 {
		threshold = defaultConfig().TimeoutSeconds
	}

	stream, err := client.Watch(ctx, connect.NewRequest(&idlepb.WatchRequest{
		ThresholdSeconds: threshold,
	}))
	if err != nil {
		if pc != nil {
			pc.Log().Warn("KbdBacklight.watchIdle", "error", err)
		}
		return
	}
	defer stream.Close()

	for stream.Receive() {
		ev := stream.Msg()
		// When a fullscreen window is present, treat the session as present
		// regardless of the timer. This is what stops the backlight from
		// switching off during a film.
		suppressed := ev.GetSuppressed() || (respect && ev.GetFullscreen())
		wantDim := s.dimEnabled &&
			ev.GetState() == idlepb.IdleState_IDLE_STATE_IDLE &&
			!suppressed
		s.setDimmed(pc, wantDim, ev.GetSuppressor().String())
	}
}

// ----------------------------------------------------------------- main ---

func main() {
	svc := &service{
		level:   1,
		restore: 1,
	}

	cfg := svc.loadConfig()
	svc.config = cfg
	svc.dimEnabled = cfg.Enabled && cfg.TimeoutSeconds > 0

	// Prefer the LED class when the kernel exposes it. systemd-backlight
	// persists and restores it across reboots, so hardware is authoritative
	// over the cached .level: start from what the LED actually reads.
	if _, err := os.Stat(sysfsBrightness); err == nil {
		svc.driver = pb.BacklightDriver_BACKLIGHT_DRIVER_SYSFS
		svc.driverNote = sysfsLEDDir
		if level, readErr := readSysfsLevel(); readErr == nil {
			svc.level = level
			if level > 0 {
				svc.restore = level
			}
		}
	} else {
		svc.driver = pb.BacklightDriver_BACKLIGHT_DRIVER_HID
		svc.driverNote = "no /sys/class/leds/asus::kbd_backlight; using hidraw fallback"
	}

	path, handler := kbdbacklightconnect.NewKbdBacklightServiceHandler(svc)

	plugin.Serve(plugin.Config{
		Name:        "kbdbacklight",
		DisplayName: "Keyboard Backlight",
		Version:     "1.0.0",
		Description: "ASUS ROG Flow X13 keyboard backlight — sysfs LED with HID fallback, plus idle-driven auto-dim via the idle plugin",
		Services: []plugin.Service{
			{
				Name:        "kbdbacklight.KbdBacklightService",
				Description: "Keyboard backlight control and auto-dim API",
				Path:        path,
				Handler:     handler,
			},
		},
		Background: func(ctx plugin.Context, stop <-chan struct{}) {
			svc.background(ctx, stop)
		},
	})
}

// background locates the idle plugin, then follows its stream until stopped.
func (s *service) background(pc plugin.Context, stop <-chan struct{}) {
	// The idle plugin may still be starting up when we load, so retry rather
	// than giving up: losing auto-dim silently would be worse than a delay.
	var client idleconnect.IdleServiceClient
	deadline := time.Now().Add(discoverTimeout)
	for time.Now().Before(deadline) {
		select {
		case <-stop:
			return
		default:
		}
		if c, err := discoverIdle(); err == nil {
			client = c
			break
		}
		select {
		case <-stop:
			return
		case <-time.After(3 * time.Second):
		}
	}
	if client == nil {
		pc.Log().Warn("KbdBacklight.background", "reason", "idle plugin not found, auto-dim disabled")
		return
	}
	s.idleMu.Lock()
	s.idleClient = client
	s.idleMu.Unlock()
	pc.Log().Info("KbdBacklight.background", "idle", "connected", "dim_enabled", s.dimEnabled)

	// The stream ends whenever the idle plugin restarts. Keep reconnecting so
	// a plugin reload does not silently disable auto-dim.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		<-stop
		cancel()
	}()

	for {
		s.watchIdle(ctx, pc)
		select {
		case <-stop:
			return
		case <-ctx.Done():
			return
		case <-time.After(3 * time.Second):
		}
	}
}

// discoverIdle locates the idle plugin through the daemon's plugin registry,
// the same way tmuxbar reaches the resources plugin.
func discoverIdle() (idleconnect.IdleServiceClient, error) {
	// The registry lookup is a one-shot call and wants a deadline. The returned
	// client must NOT have one: http.Client.Timeout bounds the whole exchange
	// including reading the response body, so any value at all would tear down
	// the Watch stream after that many seconds — which showed up as the backlight
	// plugin reconnecting every 8s and never seeing a real idle transition.
	regClient := dotfilesdv1connect.NewPluginRegistryServiceClient(
		&http.Client{Timeout: 5 * time.Second}, daemonURL)
	resp, err := regClient.GetPlugin(context.Background(), connect.NewRequest(
		&dotfilesdv1.RegistryGetPluginRequest{PluginName: "idle"}))
	if err != nil {
		return nil, err
	}
	if resp.Msg.Url == "" {
		return nil, fmt.Errorf("daemon returned no URL for the idle plugin")
	}
	return idleconnect.NewIdleServiceClient(&http.Client{}, resp.Msg.Url), nil
}
