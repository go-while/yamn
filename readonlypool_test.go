package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestDeliverOnceWithoutDisk checks that nobody gets a message again and again
// when its pool file can't be deleted or changed after the delivery, on a disk
// that went read-only for example.
func TestDeliverOnceWithoutDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs file modes")
	}
	server := setupMXDelivery(t, nil)
	server.rcptReply = map[string]string{"later@example.invalid": "451 4.7.1 try later"}
	files := []string{
		filepath.Base(writePoolMessage(t, "To: one@example.invalid\n")),
		filepath.Base(writePoolMessage(t, "To: two@example.invalid, later@example.invalid\n")),
	}
	pool := cfg.Files.Pooldir
	if err := os.Chmod(pool, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(pool, 0700) })
	for range 3 {
		sendPoolFiles(files, 0)
	}
	if err := os.Chmod(pool, 0700); err != nil {
		t.Fatal(err)
	}
	server.mu.Lock()
	server.rcptReply = nil
	server.mu.Unlock()
	sendPoolFiles(files, 0)

	server.mu.Lock()
	defer server.mu.Unlock()
	got := make(map[string]int)
	for _, session := range server.sessions {
		for _, addr := range session {
			got[addr]++
		}
	}
	for _, addr := range []string{"one@example.invalid", "two@example.invalid", "later@example.invalid"} {
		if got[addr] != 1 {
			t.Errorf("%s got the message %d times", addr, got[addr])
		}
	}
	if left := poolFilesNames(t, pool, ""); len(left) > 0 {
		t.Errorf("%q left in the pool", left)
	}
	if len(unsaved.files) > 0 {
		t.Errorf("notes left on messages that are gone: %v", unsaved.files)
	}
}
