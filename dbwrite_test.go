package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestIDLogWriteErrorKeepsPacket checks that a packet whose ID can't be
// stored stays in the pool.
func TestIDLogWriteErrorKeepsPacket(t *testing.T) {
	_, exit := setupRoundTrip(t)
	pool := actAs(t, exit, true)
	packet := encodeTestMsg([]byte("To: alice@example.invalid\n\nhi\n"), exit)
	if err := os.WriteFile(filepath.Join(pool, "i1"), packet, 0600); err != nil {
		t.Fatal(err)
	}
	IDDb.Close()
	processInpool("i", exit.secring)
	if n := len(poolFiles(t, pool, "i")); n != 1 {
		t.Errorf("%d packets kept, want 1", n)
	}
}

// TestChunkRecordWriteError checks that a chunk whose record can't be stored
// gives errPoolWrite, so its packet is kept, and leaves no chunk file.
func TestChunkRecordWriteError(t *testing.T) {
	pool := setupChunkDb(t)
	if err := ChunkDb.db.SetReadOnly(); err != nil {
		t.Fatal(err)
	}
	if err := smtpMethod([]byte("part one"), testFinal(1, 2)); !errors.Is(err, errPoolWrite) {
		t.Errorf("smtpMethod = %v, want errPoolWrite", err)
	}
	if n := len(poolFiles(t, pool, "p")); n != 0 {
		t.Errorf("%d chunk files left without a record", n)
	}
	// The same for a record that can't be read.
	ChunkDb.Close()
	if err := smtpMethod([]byte("part one"), testFinal(1, 2)); !errors.Is(err, errPoolWrite) {
		t.Errorf("smtpMethod = %v without the database, want errPoolWrite", err)
	}
}

// TestChunkReadError checks that the packet with the last chunk is kept while
// another chunk can't be read, and assembles the message later.
func TestChunkReadError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("needs file modes")
	}
	pool := setupChunkDb(t)
	first, second := testFinal(1, 2), testFinal(2, 2)
	second.messageID = first.messageID
	if err := smtpMethod([]byte("part one"), first); err != nil {
		t.Fatal(err)
	}
	chunk := filepath.Join(pool, poolFilesNames(t, pool, "p")[0])
	for _, tt := range []struct {
		mode os.FileMode
		want error
	}{{0, errPoolWrite}, {0600, nil}} {
		if err := os.Chmod(chunk, tt.mode); err != nil {
			t.Fatal(err)
		}
		if err := smtpMethod([]byte("part two"), second); !errors.Is(err, tt.want) {
			t.Errorf("chunk file with mode %o: smtpMethod = %v, want %v", tt.mode, err, tt.want)
		}
		if tt.want != nil {
			// It has all its chunks now, and isn't dropped before others.
			if err := smtpMethod([]byte("chunk"), testFinal(1, 3)); err != nil {
				t.Fatal(err)
			}
			if ok, err := ChunkDb.EvictOldest(nil, 1); !ok || err != nil {
				t.Errorf("EvictOldest = %t, %v", ok, err)
			}
		}
	}
	if m := poolFiles(t, pool, "m"); len(m) != 1 || !strings.HasSuffix(string(m[0]), "\npart onepart two") {
		t.Errorf("messages delivered: %q", m)
	}
	// With no other left it's dropped, too: the limit holds.
	third, fourth := testFinal(1, 2), testFinal(2, 2)
	fourth.messageID = third.messageID
	if err := smtpMethod([]byte("part one"), third); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(pool, poolFilesNames(t, pool, "p")[0]), 0); err != nil {
		t.Fatal(err)
	}
	if err := smtpMethod([]byte("part two"), fourth); !errors.Is(err, errPoolWrite) {
		t.Fatalf("smtpMethod = %v, want %v", err, errPoolWrite)
	}
	if ok, err := ChunkDb.EvictOldest(nil, 1); !ok || err != nil {
		t.Errorf("EvictOldest = %t, %v with only a complete message", ok, err)
	}
}
