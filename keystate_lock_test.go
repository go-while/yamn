//go:build unix

package main

import (
	"path/filepath"
	"testing"
	"time"
)

// TestKeyStateLock checks that a keyring refresh and a key pinning command
// wait while another process changes the key state (Y-72).
func TestKeyStateLock(t *testing.T) {
	setupTestConfig(t)
	dir := t.TempDir()
	cfg.Files.Pubring = filepath.Join(dir, "pubring.mix")
	cfg.Files.Keypins = filepath.Join(dir, "keypins.json")
	cfg.Urls.Pingers = nil
	cfg.Urls.Pubring, cfg.Urls.Mlist2 = "", ""
	flag.Pins = true
	for name, run := range map[string]func(){
		"refresh": func() { refreshKeyring(true) },
		"--pins":  func() { pinCommand() },
	} {
		unlock := lockKeyState()
		done := make(chan struct{})
		go func() { run(); close(done) }()
		select {
		case <-done:
			t.Errorf("%s ran while the key state was locked", name)
		case <-time.After(200 * time.Millisecond):
		}
		unlock()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s didn't run after the lock was released", name)
		}
	}
}
