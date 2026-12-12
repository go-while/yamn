//go:build unix

package main

import (
	"os"
	"path/filepath"
	"syscall"

	"github.com/Masterminds/log-go"
)

// lockKeyState takes an exclusive lock on keyring.lock next to
// files.pubring (not pubring.mix.lock: that is a pinger's file), waiting
// for it, so only one process at a time downloads the keyring or changes
// the key pins and the pingers' signature state (Y-72).  Call the returned
// function to release it.  If the lock can't be taken, it warns and goes on
// without it.
func lockKeyState() (unlock func()) {
	f, err := os.OpenFile(filepath.Join(filepath.Dir(cfg.Files.Pubring), "keyring.lock"), os.O_RDWR|os.O_CREATE, 0600)
	if err == nil {
		if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err == nil {
			return func() { f.Close() }
		}
		f.Close()
	}
	log.Warnf("Keyring lock: %s", err)
	return func() {}
}
