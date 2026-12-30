package main

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestSlotFinalValidate(t *testing.T) {
	tests := []struct {
		name      string
		bodyBytes int
		chunkNum  uint8
		numChunks uint8
		wantErr   bool
	}{
		{"empty body", 0, 1, 1, false},
		{"maximum body", bodyBytes, 1, 1, false},
		{"last of several chunks", 100, 3, 3, false},
		{"body too long", bodyBytes + 1, 1, 1, true},
		{"negative body length", -1, 1, 1, true},
		{"zero chunks", 100, 1, 0, true},
		{"chunk number zero", 100, 0, 2, true},
		{"chunk number above count", 100, 3, 2, true},
	}
	for _, tt := range tests {
		f := &slotFinal{bodyBytes: tt.bodyBytes, chunkNum: tt.chunkNum, numChunks: tt.numChunks}
		err := f.validate()
		if (err != nil) != tt.wantErr {
			t.Errorf("%s: validate() error = %v, wantErr %v", tt.name, err, tt.wantErr)
		}
	}
}

// setupChunkDb gives the test an exit remailer with an empty pool and chunk DB.
func setupChunkDb(t *testing.T) string {
	t.Helper()
	_, exit := setupRoundTrip(t)
	pool := actAs(t, exit, true)
	setupChunkDbOnly(t)
	return pool
}

// setupChunkDbOnly opens an empty chunk DB as the ChunkDb global.  It is
// restored when the test ends.
func setupChunkDbOnly(t *testing.T) {
	t.Helper()
	oldChunkDb := ChunkDb
	ChunkDb = openTestChunk(t, filepath.Join(t.TempDir(), "chunkdb"))
	ChunkDb.SetExpire(60)
	t.Cleanup(func() {
		ChunkDb.Close()
		ChunkDb = oldChunkDb
	})
}

// storedChunks returns the chunk files recorded for a message, or n empty names.
func storedChunks(t *testing.T, messageID []byte, n int) []string {
	t.Helper()
	items, err := ChunkDb.Get(messageID, n)
	if err != nil {
		t.Fatal(err)
	}
	return items
}

func testFinal(chunkNum, numChunks int) *slotFinal {
	f := newSlotFinal()
	f.setNumChunks(numChunks)
	f.setChunkNum(chunkNum)
	return f
}

// TestSmtpMethodChunks checks that a two-chunk message still assembles after
// the chunk record lookup moved ahead of pooling the chunk.
func TestSmtpMethodChunks(t *testing.T) {
	pool := setupChunkDb(t)
	first := testFinal(1, 2)
	second := testFinal(2, 2)
	second.messageID = first.messageID
	if err := smtpMethod([]byte("part one"), first); err != nil {
		t.Fatalf("First chunk: %s", err)
	}
	if n := len(poolFiles(t, pool, "p")); n != 1 {
		t.Fatalf("Expected 1 pooled chunk, got %d", n)
	}
	if err := smtpMethod([]byte("part two"), second); err != nil {
		t.Fatalf("Second chunk: %s", err)
	}
	if n := len(poolFiles(t, pool, "p")); n != 0 {
		t.Fatalf("Chunks should be removed after assembly, got %d", n)
	}
	if n := len(poolFiles(t, pool, "m")); n != 1 {
		t.Fatalf("Expected 1 assembled message, got %d", n)
	}
}

// TestChunkFileGone checks that a chunk is stored again if its record names a
// file that is gone, as after a failed write of the record.
func TestChunkFileGone(t *testing.T) {
	pool := setupChunkDb(t)
	first, second := testFinal(1, 2), testFinal(2, 2)
	second.messageID = first.messageID
	store := func(text string, chunk *slotFinal) {
		t.Helper()
		if err := smtpMethod([]byte(text), chunk); err != nil {
			t.Fatal(err)
		}
	}
	store("part one", first)
	for _, name := range poolFilesNames(t, pool, "p") {
		poolDelete(name)
	}
	store("part one", first)
	store("part two", second)
	if m := poolFiles(t, pool, "m"); len(m) != 1 || !strings.HasSuffix(string(m[0]), "\npart onepart two") {
		t.Errorf("messages delivered: %q", m)
	}
}

// TestSmtpMethodChunkCountMismatch checks that a chunk whose header disagrees
// with the stored record for the same message is rejected without panicking.
func TestSmtpMethodChunkCountMismatch(t *testing.T) {
	pool := setupChunkDb(t)
	first := testFinal(1, 2)
	if err := smtpMethod([]byte("part one"), first); err != nil {
		t.Fatalf("First chunk: %s", err)
	}
	// Chunk 3 of 3 would index past the end of the 2-entry stored record.
	mismatched := testFinal(3, 3)
	mismatched.messageID = first.messageID
	err := smtpMethod([]byte("part two"), mismatched)
	if err == nil || !strings.Contains(err.Error(), "chunk count mismatch") {
		t.Fatalf("Expected a chunk count mismatch error, got: %v", err)
	}
	// Only the first chunk should be pooled; the rejected one is not written.
	if n := len(poolFiles(t, pool, "p")); n != 1 {
		t.Fatalf("Expected 1 pooled chunk, got %d", n)
	}
}

// TestDecodeSafelyRecovers checks that a panic during decoding becomes an
// error instead of stopping the process.  A nil secret keyring makes
// decodeMsg panic on the key lookup.
func TestDecodeSafelyRecovers(t *testing.T) {
	err := decodeSafely(make([]byte, messageBytes), nil)
	if err == nil || !strings.Contains(err.Error(), "panicked") {
		t.Fatalf("Expected a recovered panic error, got: %v", err)
	}
}
