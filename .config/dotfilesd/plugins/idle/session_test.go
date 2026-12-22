package main

import "testing"

// The regression this guards: Manager.GetSession(uid) returns the session
// *leader PID*, and pasting that into the object path yields a path that does
// not exist. Every IdleHint read then fails, `idle` never updates, and
// idleSeconds() degenerates into "time since the plugin started" — which
// dims the backlight forever and locks the screen while the user is typing.
func TestSessionPathResolvesToRealObject(t *testing.T) {
	path, err := sessionPath()
	if err != nil {
		t.Fatalf("sessionPath: %v", err)
	}
	t.Logf("session object path = %s", path)

	hint, err := readIdleHint(path)
	if err != nil {
		t.Fatalf("readIdleHint(%s): %v", path, err)
	}
	t.Logf("IdleHint = %v", hint)
}
