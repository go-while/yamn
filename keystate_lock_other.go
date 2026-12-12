//go:build !unix

package main

// lockKeyState does nothing where flock isn't available.  Don't run
// --refresh or a key pinning command next to a remailer there.
func lockKeyState() (unlock func()) {
	return func() {}
}
