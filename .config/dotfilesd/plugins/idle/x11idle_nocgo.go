//go:build !cgo || !linux

// Fallback for builds without cgo. logind's IdleHint is only a boolean here
// (LightDM never drives logind's idle tracking), so the best that can be
// reported is a coarse 0/1 rather than a real elapsed time.
//
// Callers must treat a non-nil error as "idle time unavailable" and fall back
// to the safe behaviour; see idleSeconds() in main.go, which reports 0 while
// input is happening so a stale timer can never trigger a screen lock.

package main

import "fmt"

func x11IdleMillis() (int64, error) {
	return 0, fmt.Errorf("built without cgo: XScreenSaver idle query unavailable")
}

func x11Available() bool { return false }
