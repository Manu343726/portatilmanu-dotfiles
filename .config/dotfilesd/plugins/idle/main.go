// Command idle reports session inactivity for the dotfilesd plugin system.
//
// Inactivity comes from systemd-logind's `IdleHint` session property, not from
// X's idle timer. That distinction matters on this machine: logind sees input
// from every device on the seat (keyboard, trackpad, lid switch, the ASUS N-KEY
// hotkeys), whereas an X-based timer only counts what reaches the X server.
//
// A bare idle timer is also wrong for the common case of watching a film: the
// user is present but not touching anything, so the timer fires and things
// like the screen lock and the backlight shut down mid-movie. This plugin
// therefore also reports whether a window is fullscreen, and exposes that as a
// suppressor so consumers can tell "nobody is here" from "watching a film".
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"dotfilesd/plugin"
	"github.com/godbus/dbus/v5"
	pb "plugins/idle/proto/idle"
	"plugins/idle/proto/idle/idleconnect"
)

const (
	// defaultThresholdSeconds is how long the session must be quiet before it
	// counts as idle. Overridable per request.
	defaultThresholdSeconds = 300

	// pollInterval is how often the background poller re-reads the state.
	// logind's IdleHint is a bool, not a duration, so the elapsed time is
	// tracked locally from the last transition out of idle.
	pollInterval = 2 * time.Second

	// lockOffsetSeconds is subtracted from the configured lock timeout to build
	// the idle threshold the poller uses. Watching a film must not be
	// interrupted by a lock prompt the moment it ends, so the poller flips to
	// idle slightly early and this watchdog does the locking at the real
	// deadline.
	lockOffsetSeconds = 20

	// minLockTimeoutSeconds is the floor for the lock timeout.
	minLockTimeoutSeconds = 60

	logindDest    = "org.freedesktop.login1"
	logindPath    = "/org/freedesktop/login1"
	logindSession = "/org/freedesktop/login1/session/"

	configDirName  = "dotfilesd"
	configFileName = "idle.json"
	defaultLocker  = "blurlock"
)

var (
	sessionOnce      sync.Once
	sessionPathValue string
	sessionErr       error
)

// ScreenLockConfig is the on-disk form of pb.ScreenLockConfig. A struct rather
// than the proto type so a partial or missing file still yields valid settings.
type ScreenLockConfig struct {
	TimeoutSeconds    int64  `json:"timeout_seconds"`
	Enabled           bool   `json:"enabled"`
	RespectFullscreen bool   `json:"respect_fullscreen"`
	LockerCommand     string `json:"locker_command"`
}

// defaultScreenLockConfig keeps the previous xautolock behaviour — ten minutes
// — while gaining fullscreen suppression.
func defaultScreenLockConfig() ScreenLockConfig {
	return ScreenLockConfig{
		TimeoutSeconds:    600,
		Enabled:           true,
		RespectFullscreen: true,
		LockerCommand:     defaultLocker,
	}
}

// snapshot is the plugin's shared view of the world.
type snapshot struct {
	mu sync.RWMutex

	idle            bool
	since           time.Time // when the current idle spell began
	lastInput       time.Time // most recent input event seen by logind
	fullscreen      bool
	fullscreenTitle string
	inhibited       bool
	// logindOK records whether the last poll actually read IdleHint, so a
	// stalled D-Bus is visible in get-state output rather than silent.
	logindOK bool
	// logindErr is why, kept for the same reason. Empty when logindOK.
	logindErr string
}

// watcher is one Watch subscriber and the threshold it cares about.
type watcher struct {
	ch        chan struct{}
	threshold int64
}

// service implements idleconnect.IdleServiceHandler.
type service struct {
	snap     *snapshot
	watchers map[int]*watcher
	watchSeq int
	watchMu  sync.Mutex

	// lastVerdict caches the idle verdict per threshold so a crossing can be
	// detected. Without this, a subscriber asking for a 300s threshold would
	// only ever be woken by logind flipping IdleHint, and would never hear
	// about the 300s mark it actually subscribed for.
	lastVerdict map[int64]bool

	lockMu  sync.Mutex
	lockCfg ScreenLockConfig

	// thresholdSeconds is the idle threshold the poller uses by default,
	// derived from the lock timeout. Written once at startup, read afterwards.
	thresholdSeconds int64

	// idleFn is the idle-time source in milliseconds. nil means the X server;
	// tests substitute a fixed value.
	idleFn func() (int64, error)
}

func newService() *service {
	return &service{
		snap:        &snapshot{lastInput: time.Now()},
		lockCfg:     defaultScreenLockConfig(),
		watchers:    make(map[int]*watcher),
		lastVerdict: make(map[int64]bool),
	}
}

// notifyWatchers wakes every Watch subscriber so it can re-evaluate.
func (s *service) notifyWatchers() {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	for _, w := range s.watchers {
		close(w.ch)
		// The subscriber re-arms by replacing the channel, but until it does
		// this watcher must not be woken again or we would close it twice.
		w.ch = nil
	}
}

// thresholdsInUse is every threshold anyone is waiting on: the plugin default
// plus each subscriber's own.
func (s *service) thresholdsInUse() []int64 {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	out := []int64{s.thresholdSeconds}
	if out[0] <= 0 {
		out[0] = defaultThresholdSeconds
	}
	for _, w := range s.watchers {
		if w.threshold > 0 && w.threshold != out[0] {
			out = append(out, w.threshold)
		}
	}
	return out
}

// crossings reports whether any watched threshold changed its idle verdict since
// the last tick. This is what makes a subscriber's own threshold meaningful:
// logind only tells us *that* input stopped, never *when* the 300s mark passed.
func (s *service) crossings() bool {
	changed := false
	for _, th := range s.thresholdsInUse() {
		now, _ := s.verdict(th)
		isIdle := now == pb.IdleState_IDLE_STATE_IDLE
		if prev, ok := s.lastVerdict[th]; !ok || prev != isIdle {
			s.lastVerdict[th] = isIdle
			changed = true
		}
	}
	return changed
}

func (s *service) addWatcher(ch chan struct{}, threshold int64) {
	s.watchMu.Lock()
	s.watchSeq++
	s.watchers[s.watchSeq] = &watcher{ch: ch, threshold: threshold}
	s.watchMu.Unlock()
}

// removeWatcher drops a subscriber. Its channel may already be closed.
func (s *service) removeWatcher(ch chan struct{}) {
	s.watchMu.Lock()
	defer s.watchMu.Unlock()
	for id, w := range s.watchers {
		if w.ch == ch {
			delete(s.watchers, id)
			return
		}
	}
}

// rearmWatcher replaces a subscriber's channel after it was woken. The old one
// is closed, so the id is reused only after removing the stale entry.
func (s *service) rearmWatcher(old chan struct{}, fresh chan struct{}, threshold int64) {
	s.watchMu.Lock()
	for _, w := range s.watchers {
		if w.ch == nil || w.ch == old {
			w.ch = fresh
			w.threshold = threshold
			s.watchMu.Unlock()
			return
		}
	}
	s.watchMu.Unlock()
	s.addWatcher(fresh, threshold)
}

// ---------------------------------------------------------------- logind ---

// sessionPath finds the object path of this user's graphical logind session.
//
// logind's Manager.GetSession takes a *session ID string* and returns the object
// path; it does not take a uid. The ID is in XDG_SESSION_ID, which systemd
// exports to every session unit, so that is the cheap path. Without it (a
// plugin started outside the session scope), fall back to scanning ListSessions
// for the newest x11 session owned by this user — a display manager normally
// leaves a non-graphical audit session behind, which must not be picked.
//
// The result is cached: the session does not change during a login and this runs
// on every poll.
func sessionPath() (string, error) {
	sessionOnce.Do(func() {
		sessionPathValue, sessionErr = discoverSessionPath()
	})
	return sessionPathValue, sessionErr
}

func discoverSessionPath() (string, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return "", err
	}
	mgr := conn.Object(logindDest, dbus.ObjectPath(logindPath))

	if id := os.Getenv("XDG_SESSION_ID"); id != "" {
		var path dbus.ObjectPath
		if err := mgr.Call("org.freedesktop.login1.Manager.GetSession",
			0, id).Store(&path); err != nil {
			return "", fmt.Errorf("GetSession(%q): %w", id, err)
		}
		if path != "" {
			return string(path), nil
		}
	}

	uid := uint32(os.Getuid())
	// ListSessions returns a(susso) — an array of (id, uid, user, seat,
	// object-path) tuples. godbus hands that over as [][]interface{}, so decode
	// by hand rather than trying to store into a typed slice.
	var tuples [][]any
	if err := mgr.Call("org.freedesktop.login1.Manager.ListSessions", 0).Store(&tuples); err != nil {
		return "", fmt.Errorf("ListSessions: %w", err)
	}

	for _, t := range tuples {
		if len(t) < 5 {
			continue
		}
		// t[1] is the uid of the session's owner; t[4] its object path.
		if got, ok := t[1].(uint32); !ok || got != uid {
			continue
		}
		path, ok := t[4].(dbus.ObjectPath)
		if !ok || path == "" {
			continue
		}
		// A display manager leaves a non-graphical audit session behind, so
		// require a real graphical session.
		if typ, err := sessionString(conn, path, "Type"); err != nil || typ != "x11" {
			continue
		}
		return string(path), nil
	}
	return "", fmt.Errorf("no x11 logind session for uid %d (XDG_SESSION_ID=%q, %d sessions)",
		uid, os.Getenv("XDG_SESSION_ID"), len(tuples))
}

func sessionProp(conn *dbus.Conn, path dbus.ObjectPath, name string) (dbus.Variant, error) {
	return conn.Object(logindDest, path).GetProperty("org.freedesktop.login1.Session." + name)
}

func sessionUint32(conn *dbus.Conn, path dbus.ObjectPath, name string) (uint32, error) {
	v, err := sessionProp(conn, path, name)
	if err != nil {
		return 0, err
	}
	switch n := v.Value().(type) {
	case uint32:
		return n, nil
	case uint64:
		return uint32(n), nil
	case int64:
		return uint32(n), nil
	}
	return 0, fmt.Errorf("Session.%s is %T, want an integer", name, v.Value())
}

func sessionUint64(conn *dbus.Conn, path dbus.ObjectPath, name string) (uint64, error) {
	v, err := sessionProp(conn, path, name)
	if err != nil {
		return 0, err
	}
	switch n := v.Value().(type) {
	case uint64:
		return n, nil
	case uint32:
		return uint64(n), nil
	case int64:
		return uint64(n), nil
	}
	return 0, fmt.Errorf("Session.%s is %T, want an integer", name, v.Value())
}

func sessionString(conn *dbus.Conn, path dbus.ObjectPath, name string) (string, error) {
	v, err := sessionProp(conn, path, name)
	if err != nil {
		return "", err
	}
	s, ok := v.Value().(string)
	if !ok {
		return "", fmt.Errorf("Session.%s is %T, want string", name, v.Value())
	}
	return s, nil
}

// readIdleHint asks logind whether the session is idle. This is the only
// authoritative source; everything else is derived from it.
func readIdleHint(path string) (bool, error) {
	conn, err := dbus.SystemBus()
	if err != nil {
		return false, err
	}
	v, err := conn.Object(logindDest, dbus.ObjectPath(path)).
		GetProperty("org.freedesktop.login1.Session.IdleHint")
	if err != nil {
		return false, err
	}
	b, ok := v.Value().(bool)
	if !ok {
		return false, fmt.Errorf("IdleHint is %T, want bool", v.Value())
	}
	return b, nil
}

// logindHealthy reports whether the last poll read IdleHint successfully.
func (s *service) logindHealthy() bool {
	s.snap.mu.RLock()
	defer s.snap.mu.RUnlock()
	return s.snap.logindOK
}

// logLogindHealth surfaces a logind read failure once, at the transition,
// rather than on every poll.
func (s *service) logLogindHealth(pc plugin.Context, ok bool) {
	s.snap.mu.RLock()
	detail := s.snap.logindErr
	s.snap.mu.RUnlock()
	if ok {
		pc.Log().Info("Idle.logind", "state", "reachable")
	} else {
		pc.Log().Warn("Idle.logind", "state", "unreachable", "error", detail)
	}
}

// ------------------------------------------------------------------- X11 ---

// readFullscreen reports whether a window is fullscreen on the active output,
// along with its title. Used as a suppressor signal: a fullscreen window is
// almost always a video player or a game, i.e. the user is present.
func readFullscreen() (bool, string) {
	// _NET_CLIENT_LIST_STACKING, topmost entry, then _NET_WM_STATE for
	// _NET_WM_STATE_FULLSCREEN. Two calls through xprop; deliberately no
	// dependency on an X client library for two values.
	out, err := exec.Command("xprop", "-root", "-notype", "_NET_CLIENT_LIST_STACKING").Output()
	if err != nil {
		return false, ""
	}
	list := parseHexList(string(out))
	if len(list) == 0 {
		return false, ""
	}

	// The stacking list is bottom-to-top, so the last entry is on top. If it
	// is not fullscreen, fall back to scanning the whole stack: a video player
	// is not always the focused window.
	for i := len(list) - 1; i >= 0; i-- {
		if isFullscreenWindow(list[i]) {
			return true, windowName(list[i])
		}
	}
	return false, ""
}

func isFullscreenWindow(win string) bool {
	out, err := exec.Command("xprop", "-id", win, "_NET_WM_STATE").Output()
	if err != nil {
		return false
	}
	return strings.Contains(string(out), "_NET_WM_STATE_FULLSCREEN")
}

func windowName(win string) string {
	out, err := exec.Command("xprop", "-id", win, "-notype", "WM_NAME").Output()
	if err != nil {
		return ""
	}
	if i := strings.Index(string(out), "= "); i >= 0 {
		return strings.TrimSpace(string(out)[i+2:])
	}
	return ""
}

// parseHexList pulls window ids out of xprop's hex-list output.
func parseHexList(s string) []string {
	i := strings.Index(s, "# ")
	if i < 0 {
		return nil
	}
	var out []string
	for _, f := range strings.Fields(s[i+2:]) {
		if f != "0x0" {
			out = append(out, f)
		}
	}
	return out
}

// --------------------------------------------------------------- sampling ---

// sample refreshes the snapshot and reports whether anything changed.
func (s *service) sample() bool {
	// Read outside the lock: the D-Bus and xprop calls are slow enough that
	// holding snap.mu across them would stall every reader.
	path, pathErr := sessionPath()
	var hint bool
	var hintErr error
	if pathErr == nil {
		hint, hintErr = readIdleHint(path)
	}
	fullscreen, title := readFullscreen()

	s.snap.mu.Lock()
	defer s.snap.mu.Unlock()

	changed := false
	now := time.Now()

	// A failed read must not be silently treated as "no change": that leaves
	// `idle` stale and, because idleSeconds() is derived from it, can keep the
	// session looking idle long after the user came back. Clearing `idle` on
	// error makes a read failure fail safe — the worst case is that the
	// backlight comes back on, never that the screen locks itself.
	if pathErr != nil || hintErr != nil {
		if s.snap.idle {
			s.snap.idle = false
			s.snap.lastInput = now
			changed = true
		}
		s.snap.logindOK = false
		s.snap.logindErr = "idleHint"
		if pathErr != nil {
			s.snap.logindErr = "sessionPath: " + pathErr.Error()
		} else {
			s.snap.logindErr = "readIdleHint: " + hintErr.Error()
		}
	} else {
		s.snap.logindOK = true
		s.snap.logindErr = ""
		if hint != s.snap.idle {
			s.snap.idle = hint
			changed = true
			if hint {
				s.snap.since = now
			} else {
				s.snap.lastInput = now
			}
		}
	}

	if fullscreen != s.snap.fullscreen || (fullscreen && title != s.snap.fullscreenTitle) {
		s.snap.fullscreen = fullscreen
		if fullscreen {
			s.snap.fullscreenTitle = title
		} else {
			s.snap.fullscreenTitle = ""
		}
		changed = true
	}

	return changed
}

// idleSeconds reports how long the session has been without input, in seconds.
//
// X's idle timer is the source of truth. logind's IdleHint is only kept as a
// secondary signal because on this machine it never flips: it is driven by the
// display manager through org.gnome.Mutter.IdleMonitor, and LightDM does not
// implement that interface. Trusting it alone means IdleHint == false forever.
//
// Returns 0 when the timer cannot be read, with no fallback estimate. That is
// deliberate: logind's IdleHint is a bool, so any "seconds since" derived from
// it is an invention that grows without bound while nothing refreshes it — the
// exact failure that made the screen lock itself. 0 is the safe answer, because
// it can only postpone an idle action, never trigger one spuriously.
func (s *service) idleSeconds() int64 {
	ms, err := s.idleSource()
	if err != nil {
		return 0
	}
	return ms / 1000
}

// idleSource returns the idle time in milliseconds. A field so tests can inject
// a deterministic clock instead of the live X server.
func (s *service) idleSource() (int64, error) {
	if s.idleFn != nil {
		return s.idleFn()
	}
	return x11IdleMillis()
}

// suppressor reports what, if anything, is keeping an idle session awake.
func (s *service) suppressor() (bool, pb.IdleSuppressor) {
	s.snap.mu.RLock()
	defer s.snap.mu.RUnlock()
	switch {
	case s.snap.fullscreen:
		return true, pb.IdleSuppressor_IDLE_SUPPRESSOR_FULLSCREEN
	case s.snap.inhibited:
		return true, pb.IdleSuppressor_IDLE_SUPPRESSOR_INHIBITOR
	default:
		return false, pb.IdleSuppressor_IDLE_SUPPRESSOR_NONE
	}
}

func (s *service) fullscreenTitle() string {
	s.snap.mu.RLock()
	defer s.snap.mu.RUnlock()
	return s.snap.fullscreenTitle
}

// verdict combines the timer with the suppressor: the session is only really
// idle if nothing says the user is still there.
func (s *service) verdict(threshold int64) (pb.IdleState, bool) {
	suppressed, _ := s.suppressor()
	if s.idleSeconds() >= threshold && !suppressed {
		return pb.IdleState_IDLE_STATE_IDLE, false
	}
	return pb.IdleState_IDLE_STATE_ACTIVE, suppressed
}

// resolveThreshold turns a request threshold into the effective one, falling
// back to the value derived from the lock configuration.
func (s *service) resolveThreshold(requested int64) int64 {
	if requested > 0 {
		return requested
	}
	if s.thresholdSeconds > 0 {
		return s.thresholdSeconds
	}
	return defaultThresholdSeconds
}

// applyDefaultThreshold derives the plugin's default idle threshold from the
// configured lock timeout, minus a small offset so the lock watchdog — which
// waits for the full timeout — fires after consumers have already seen the
// idle edge. Recomputed whenever the lock config changes.
func (s *service) applyDefaultThreshold() int64 {
	s.lockMu.Lock()
	lockTimeout := s.lockCfg.TimeoutSeconds
	s.lockMu.Unlock()

	if lockTimeout > lockOffsetSeconds {
		s.thresholdSeconds = lockTimeout - lockOffsetSeconds
	} else {
		s.thresholdSeconds = defaultThresholdSeconds
	}
	return s.thresholdSeconds
}

// ------------------------------------------------------------ config I/O ---

func configPath() string {
	base := os.Getenv("XDG_CONFIG_HOME")
	if base == "" {
		base = filepath.Join(os.Getenv("HOME"), ".config")
	}
	return filepath.Join(base, configDirName, configFileName)
}

func (s *service) loadScreenLockConfig() ScreenLockConfig {
	cfg := defaultScreenLockConfig()
	data, err := os.ReadFile(configPath())
	if err != nil {
		return cfg
	}
	// Overlay onto the defaults so a partial file still produces valid
	// settings rather than a zero timeout with locking disabled.
	if err := json.Unmarshal(data, &cfg); err != nil {
		return defaultScreenLockConfig()
	}
	if cfg.TimeoutSeconds < 0 {
		cfg.TimeoutSeconds = 0
	}
	if cfg.LockerCommand == "" {
		cfg.LockerCommand = defaultLocker
	}
	return cfg
}

func saveScreenLockConfig(cfg ScreenLockConfig) error {
	path := configPath()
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

// ------------------------------------------------------------------- RPC ---

func (s *service) GetState(ctx context.Context, req *connect.Request[pb.GetStateRequest]) (*connect.Response[pb.GetStateResponse], error) {
	pc := plugin.ExtractContext(ctx)

	threshold := s.resolveThreshold(req.Msg.ThresholdSeconds)

	state, suppressed := s.verdict(threshold)
	_, suppressorName := s.suppressor()

	s.snap.mu.RLock()
	fullscreen := s.snap.fullscreen
	inhibited := s.snap.inhibited
	logindOK := s.snap.logindOK
	logindErr := s.snap.logindErr
	s.snap.mu.RUnlock()

	resp := &pb.GetStateResponse{
		State:            state,
		IdleSeconds:      s.idleSeconds(),
		Fullscreen:       fullscreen,
		Inhibited:        inhibited,
		Suppressed:       suppressed,
		Suppressor:       suppressorName,
		ThresholdSeconds: threshold,
		FullscreenTitle:  s.fullscreenTitle(),
		LogindOk:         logindOK,
	}

	if pc != nil {
		pc.Log().Info("Idle.GetState",
			"state", state.String(),
			"idle_seconds", resp.IdleSeconds,
			"suppressed", suppressed,
		)
		if pc.RenderOutput() {
			fmt.Fprintf(pc.Stdout(), "state:     %s\n", state)
			fmt.Fprintf(pc.Stdout(), "idle:      %ds (threshold %ds)\n", resp.IdleSeconds, threshold)
			if !logindOK {
				fmt.Fprintf(pc.Stderr(), "warning: %s; idle_seconds not trustworthy\n", logindErr)
			}
			if fullscreen {
				fmt.Fprintf(pc.Stdout(), "fullscreen: %s\n", resp.FullscreenTitle)
			}
			if suppressed {
				fmt.Fprintf(pc.Stdout(), "suppressed: %s\n", suppressorName)
			}
		}
	}

	return connect.NewResponse(resp), nil
}

func (s *service) Watch(ctx context.Context, req *connect.Request[pb.WatchRequest], stream *connect.ServerStream[pb.IdleEvent]) error {
	pc := plugin.ExtractContext(ctx)

	threshold := s.resolveThreshold(req.Msg.ThresholdSeconds)

	// A per-stream channel, closed whenever the poller sees a change relevant to
	// this subscriber's threshold. Re-armed after every wake.
	changed := make(chan struct{})
	s.addWatcher(changed, threshold)
	defer s.removeWatcher(changed)

	// Send immediately so the client has a baseline before waiting.
	send := func() error {
		state, suppressed := s.verdict(threshold)
		_, suppressorName := s.suppressor()
		s.snap.mu.RLock()
		fullscreen := s.snap.fullscreen
		s.snap.mu.RUnlock()
		return stream.Send(&pb.IdleEvent{
			State:           state,
			IdleSeconds:     s.idleSeconds(),
			Suppressed:      suppressed,
			Suppressor:      suppressorName,
			Fullscreen:      fullscreen,
			FullscreenTitle: s.fullscreenTitle(),
		})
	}

	if pc != nil {
		pc.Log().Info("Idle.Watch", "streaming", true, "threshold_seconds", threshold)
	}

	if err := send(); err != nil {
		return err
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case _, ok := <-changed:
			if !ok {
				// The poller closed this channel to wake us; take a fresh one.
				fresh := make(chan struct{})
				s.rearmWatcher(changed, fresh, threshold)
				changed = fresh
			}
			if err := send(); err != nil {
				return err
			}
		}
	}
}

func (s *service) GetScreenLockConfig(ctx context.Context, _ *connect.Request[pb.GetScreenLockConfigRequest]) (*connect.Response[pb.GetScreenLockConfigResponse], error) {
	pc := plugin.ExtractContext(ctx)
	s.lockMu.Lock()
	cfg := s.lockCfg
	s.lockMu.Unlock()

	resp := &pb.GetScreenLockConfigResponse{
		Config: &pb.ScreenLockConfig{
			TimeoutSeconds:    cfg.TimeoutSeconds,
			Enabled:           cfg.Enabled,
			RespectFullscreen: cfg.RespectFullscreen,
			LockerCommand:     cfg.LockerCommand,
		},
		ConfigPath: configPath(),
	}
	if pc != nil && pc.RenderOutput() {
		state := "disabled"
		if resp.Config.Enabled {
			state = fmt.Sprintf("%ds", resp.Config.TimeoutSeconds)
		}
		fmt.Fprintf(pc.Stdout(), "enabled:            %v (%s)\n", resp.Config.Enabled, state)
		fmt.Fprintf(pc.Stdout(), "respect_fullscreen: %v\n", resp.Config.RespectFullscreen)
		fmt.Fprintf(pc.Stdout(), "locker:             %s\n", resp.Config.LockerCommand)
		fmt.Fprintf(pc.Stdout(), "config:             %s\n", resp.ConfigPath)
	}
	return connect.NewResponse(resp), nil
}

func (s *service) SetScreenLockConfig(ctx context.Context, req *connect.Request[pb.SetScreenLockConfigRequest]) (*connect.Response[pb.SetScreenLockConfigResponse], error) {
	c := req.Msg.GetConfig()
	if c == nil {
		return connect.NewResponse(&pb.SetScreenLockConfigResponse{
			Success: false,
			Message: "config is required; read GetScreenLockConfig, modify, and send it back in full",
		}), nil
	}
	// Replace semantics, per the proto. proto3 cannot distinguish an unset bool
	// from false, so a partial update would be silently ambiguous.
	if c.TimeoutSeconds != 0 && c.TimeoutSeconds < minLockTimeoutSeconds {
		return connect.NewResponse(&pb.SetScreenLockConfigResponse{
			Success: false,
			Message: fmt.Sprintf("timeout_seconds must be 0 (off) or at least %d, got %d",
				minLockTimeoutSeconds, c.TimeoutSeconds),
		}), nil
	}

	cfg := ScreenLockConfig{
		TimeoutSeconds:    c.TimeoutSeconds,
		Enabled:           c.Enabled,
		RespectFullscreen: c.RespectFullscreen,
		LockerCommand:     c.LockerCommand,
	}
	if cfg.TimeoutSeconds < 0 {
		cfg.TimeoutSeconds = 0
	}
	if cfg.LockerCommand == "" {
		cfg.LockerCommand = defaultLocker
	}

	if err := saveScreenLockConfig(cfg); err != nil {
		return connect.NewResponse(&pb.SetScreenLockConfigResponse{Success: false, Message: err.Error()}), nil
	}
	s.lockMu.Lock()
	s.lockCfg = cfg
	s.lockMu.Unlock()

	// The default threshold derives from the lock timeout, so it has to follow.
	s.applyDefaultThreshold()
	// Force a re-evaluation against the new default immediately.
	s.crossings()

	return connect.NewResponse(&pb.SetScreenLockConfigResponse{
		Success: true,
		Message: "saved to " + configPath(),
		Config: &pb.ScreenLockConfig{
			TimeoutSeconds:    cfg.TimeoutSeconds,
			Enabled:           cfg.Enabled,
			RespectFullscreen: cfg.RespectFullscreen,
			LockerCommand:     cfg.LockerCommand,
		},
	}), nil
}

// -------------------------------------------------------------- watchdog ---

// watchScreenLock locks the display once the configured timeout is reached.
//
// It deliberately ignores the suppressor until the full timeout has elapsed.
// The poller flips to idle early (by lockOffsetSeconds) so other watchers get
// their turn, but the lock must wait for the real deadline — otherwise closing
// a fullscreen video would instantly prompt for a password. The fullscreen
// suppressor is still honoured once past the deadline, so a film that is still
// running after the timeout does not lock either.
func (s *service) watchScreenLock(ctx context.Context) {
	wasLocked := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}

		s.lockMu.Lock()
		cfg := s.lockCfg
		s.lockMu.Unlock()

		if !cfg.Enabled || cfg.TimeoutSeconds <= 0 {
			wasLocked = false
			continue
		}

		s.snap.mu.RLock()
		fullscreen := s.snap.fullscreen
		s.snap.mu.RUnlock()

		elapsed := s.idleSeconds()
		overdue := elapsed >= cfg.TimeoutSeconds
		suppressed := cfg.RespectFullscreen && fullscreen

		if overdue && !suppressed {
			if !wasLocked {
				wasLocked = true
				s.lockScreen(ctx, cfg)
			}
			continue
		}
		wasLocked = false
	}
}

func (s *service) lockScreen(ctx context.Context, cfg ScreenLockConfig) {
	pc := plugin.ExtractContext(ctx)
	cmd := cfg.LockerCommand
	if cmd == "" {
		cmd = defaultLocker
	}
	if pc != nil {
		pc.Log().Info("Idle.lockScreen", "command", cmd, "timeout_seconds", cfg.TimeoutSeconds)
	}
	// Fire and forget: the locker blocks until the screen is unlocked, so it
	// must not run on the poller goroutine.
	go func() {
		if err := exec.Command("sh", "-c", cmd).Start(); err != nil && pc != nil {
			pc.Log().Warn("Idle.lockScreen", "command", cmd, "error", err)
		}
	}()
}

func main() {
	svc := newService()
	svc.lockCfg = svc.loadScreenLockConfig()
	path, handler := idleconnect.NewIdleServiceHandler(svc)

	plugin.Serve(plugin.Config{
		Name:        "idle",
		DisplayName: "Idle",
		Version:     "1.0.0",
		Description: "Session inactivity detection — logind IdleHint plus fullscreen-window suppression, and fullscreen-aware screen locking",
		Services: []plugin.Service{
			{
				Name:        "idle.IdleService",
				Description: "Idle state, suppression, and screen-lock API",
				Path:        path,
				Handler:     handler,
			},
		},
		Background: func(pc plugin.Context, stop <-chan struct{}) {
			lockCtx, cancelLock := context.WithCancel(context.Background())
			defer cancelLock()
			go func() {
				<-stop
				cancelLock()
			}()
			go svc.watchScreenLock(lockCtx)

			// Sample immediately, then on a ticker. Subscribers are woken both
			// on a raw state change (input stopped, fullscreen toggled) and on
			// a threshold crossing — the latter is what lets a caller ask for
			// "tell me at 300s" and actually be told.
			svc.applyDefaultThreshold()
			svc.sample()
			svc.crossings()
			pc.Log().Info("Idle.Background",
				"threshold_seconds", svc.thresholdSeconds,
				"lock_timeout_seconds", svc.lockCfg.TimeoutSeconds)
			ticker := time.NewTicker(pollInterval)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					pc.Log().Info("Idle.Background", "reason", "stop requested")
					return
				case <-ticker.C:
					wasOK := svc.logindHealthy()
					if svc.sample() || svc.crossings() {
						svc.notifyWatchers()
					}
					if nowOK := svc.logindHealthy(); nowOK != wasOK {
						svc.logLogindHealth(pc, nowOK)
					}
				}
			}
		},
	})
}
