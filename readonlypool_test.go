package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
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

// TestMixWithoutDisk checks that the messages a pool can't get rid of are no
// cover for the others: the last ones stay until there are new ones.
func TestMixWithoutDisk(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs file modes")
	}
	server := setupMXDelivery(t, nil)
	cfg.Pool.Size, cfg.Pool.MinSend, cfg.Pool.Rate = 5, 5, 100
	const later = "later@example.invalid"
	server.rcptReply = map[string]string{later: "451 4.7.1 try later"}
	const messages = 12
	writePoolMessage(t, "To: "+later+"\n")
	for n := range messages {
		writePoolMessage(t, fmt.Sprintf("To: r%d@example.invalid\n", n))
	}
	sent := func() int {
		server.mu.Lock()
		defer server.mu.Unlock()
		return len(server.sessions)
	}
	pool := cfg.Files.Pooldir
	if err := os.Chmod(pool, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(pool, 0700) })
	for range 100 {
		sendMix()
	}
	if left := messages - sent(); left < cfg.Pool.Size-1 || left > cfg.Pool.Size+cfg.Pool.MinSend {
		t.Errorf("%d messages are left in the mix, want about the %d of pool.size", left, cfg.Pool.Size)
	}
	if err := os.Chmod(pool, 0700); err != nil {
		t.Fatal(err)
	}
	sendMix()
	if left, files := messages-sent(), len(poolFilesNames(t, pool, "")); files > left+1 {
		t.Errorf("%d files in the pool, want %d and %s's", files, left, later)
	}
}

// TestPutOffWithoutDisk checks that a message whose file couldn't be renamed
// after a failed try is a retry as soon as it can be, from then on.
func TestPutOffWithoutDisk(t *testing.T) {
	setupMXDelivery(t, nil)
	name := filepath.Base(writePoolMessage(t, "To: later@example.invalid\n"))
	unsaved.set(name, unsavedNote{tried: true, done: []string{"one@example.invalid"}})
	t.Cleanup(func() { unsaved.set(name, unsavedNote{}) })
	cfg.Pool.Size, cfg.Pool.MinSend, cfg.Pool.Rate = 0, 1, 100
	if batch := binomialMix(); len(batch) > 0 {
		t.Errorf("the mix has %q", batch)
	}
	retries := retryFiles()
	if len(retries) != 1 || time.Until(retries[0].due) < retryWait-time.Minute {
		t.Fatalf("retries: %v, want one that is due in %s", retries, retryWait)
	}
	if note := unsaved.get(retries[0].name); note.tried || len(note.done) != 1 {
		t.Errorf("note after renaming the file: %+v, want only the recipient that is done with", note)
	}
	// The same after a later try, whose time couldn't be written.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(cfg.Files.Pooldir, retries[0].name), old, old); err != nil {
		t.Fatal(err)
	}
	unsaved.set(name, unsavedNote{tried: true})
	if due := dueRetries(); len(due) > 0 {
		t.Errorf("%q is due again at once", due)
	}
	if left := poolFilesNames(t, cfg.Files.Pooldir, "d2-"); len(left) != 1 {
		t.Errorf("retries for the second time: %q", left)
	}
}
