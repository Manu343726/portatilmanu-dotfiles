//go:build cgo && linux

// X11 idle detection via the MIT-SCREEN-SAVER extension.
//
// logind's Session.IdleHint is unusable as an idle *timer* on this machine: it
// only becomes true when a display manager feeds logind through the
// org.gnome.Mutter.IdleMonitor interface, and this session runs under LightDM,
// which does not implement it. It therefore reports "not idle" forever, which
// would make every timeout fire immediately.
//
// X's own idle timer is the reliable source here — it is what xautolock used —
// and XScreenSaverQueryInfo returns it directly in milliseconds.
//
// The plugin works fine without cgo; the pure-Go fallback in idle_nocgo.go
// degrades to logind's boolean, which is coarser but not wrong in the
// dangerous direction.

package main

/*
#cgo LDFLAGS: -lXss -lX11
#include <X11/Xlib.h>
#include <X11/extensions/scrnsaver.h>

// x11IdleMillis returns the X idle time in milliseconds, or -1 on failure.
static long x11IdleMillis(void) {
	static Display *dpy = NULL;
	XScreenSaverInfo *info;
	unsigned long idle;

	if (dpy == NULL) {
		dpy = XOpenDisplay(NULL);
		if (dpy == NULL)
			return -1;
	}

	info = XScreenSaverAllocInfo();
	if (info == NULL)
		return -1;

	if (!XScreenSaverQueryInfo(dpy, DefaultRootWindow(dpy), info)) {
		XFree(info);
		return -1;
	}
	idle = info->idle;
	XFree(info);
	return (long)idle;
}
*/
import "C"

import (
	"fmt"
	"sync"
	"time"
)

var (
	x11Once sync.Once
	x11Err  error
)

// x11IdleMillis returns milliseconds since the last input event on the X
// display. It opens the display once and keeps the connection.
//
// Note this counts *all* X input — keyboard and pointer alike — which is the
// same semantics xautolock had.
func x11IdleMillis() (int64, error) {
	x11Once.Do(func() {
		if C.x11IdleMillis() < 0 {
			x11Err = fmt.Errorf("XScreenSaverQueryInfo failed (is DISPLAY set?)")
		}
	})
	if x11Err != nil {
		return 0, x11Err
	}
	return int64(C.x11IdleMillis()), nil
}

// x11Available reports whether the idle query is usable.
func x11Available() bool {
	_, err := x11IdleMillis()
	return err == nil
}

var _ = time.Now
