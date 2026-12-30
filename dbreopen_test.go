package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/syndtr/goleveldb/leveldb"
)

// TestReopenDBs checks that after a failed write the databases are opened
// again, the kept packet is delivered, and an ID that couldn't be forgotten
// at the time is forgotten.
func TestReopenDBs(t *testing.T) {
	_, exit := setupRoundTrip(t)
	pool := actAs(t, exit, true)
	setupChunkDbOnly(t)
	t.Cleanup(func() {
		IDDb.Close()
		ChunkDb.Close()
	})
	packet := encodeTestMsg([]byte("To: alice@example.invalid\n\nhi\n"), exit)
	if err := os.WriteFile(filepath.Join(pool, "i1"), packet, 0600); err != nil {
		t.Fatal(err)
	}
	known := []byte("0123456789abcdef")
	if _, err := IDDb.Unique(known); err != nil {
		t.Fatal(err)
	}
	unforgotten = [][]byte{known}
	IDDb.Close()
	processInpool("i", exit.secring)
	if !dbFailed {
		t.Fatal("the failed write wasn't noticed")
	}
	if err := reopenDBs(); err != nil {
		t.Fatal(err)
	}
	if dbFailed || len(unforgotten) != 0 {
		t.Errorf("after reopening: dbFailed %v, %d IDs not forgotten", dbFailed, len(unforgotten))
	}
	if unique, err := IDDb.Unique(known); !unique || err != nil {
		t.Errorf("Unique = %v, %v for a forgotten ID", unique, err)
	}
	processInpool("i", exit.secring)
	if i, m := len(poolFiles(t, pool, "i")), len(poolFiles(t, pool, "m")); i != 0 || m != 1 {
		t.Errorf("%d packets left, %d messages delivered, want 0 and 1", i, m)
	}
}

// idLogReadOnly makes every write to the ID log fail, but no read.
func idLogReadOnly(t *testing.T) {
	t.Helper()
	db := (*leveldb.DB)(reflect.ValueOf(IDDb).Elem().FieldByName("db").UnsafePointer())
	if err := db.SetReadOnly(); err != nil {
		t.Fatal(err)
	}
}

// TestNextPacketAfterFailedWrite checks that the databases are opened again
// right after a failed write, before the next packet is processed: its ID could
// be lost otherwise.
func TestNextPacketAfterFailedWrite(t *testing.T) {
	_, exit := setupRoundTrip(t)
	pool := actAs(t, exit, true)
	setupChunkDbOnly(t)
	t.Cleanup(func() {
		IDDb.Close()
		ChunkDb.Close()
	})
	for _, name := range []string{"i1", "i2"} {
		packet := encodeTestMsg([]byte("To: alice@example.invalid\n\nhi\n"), exit)
		if err := os.WriteFile(filepath.Join(pool, name), packet, 0600); err != nil {
			t.Fatal(err)
		}
	}
	idLogReadOnly(t)
	for n, want := range [][2]int{{1, 1}, {0, 2}} {
		processInpool("i", exit.secring)
		if got := [2]int{len(poolFiles(t, pool, "i")), len(poolFiles(t, pool, "m"))}; got != want {
			t.Errorf("run %d: %v packets left and messages delivered, want %v", n+1, got, want)
		}
	}
}

// TestForgetAtTheEnd checks that a run which couldn't write the ID of its last
// packet leaves no ID in the log: the next run would drop the packet.
func TestForgetAtTheEnd(t *testing.T) {
	setupRoundTrip(t)
	cfg.Files.IDlog = filepath.Join(t.TempDir(), "idlog")
	cfg.Files.ChunkDB = filepath.Join(t.TempDir(), "chunkdb")
	id := []byte("the packet's ID!")
	for range 2 {
		if err := openDBs(); err != nil {
			t.Fatal(err)
		}
		if unique, err := IDDb.Unique(id); !unique || err != nil {
			t.Fatalf("Unique = %t, %v: the kept packet is taken for a replay", unique, err)
		}
		dbFailed, unforgotten = true, [][]byte{id}
		closeDBs()
	}
	if dbFailed || len(unforgotten) > 0 {
		t.Errorf("dbFailed %t, %d IDs left", dbFailed, len(unforgotten))
	}
}

// TestUnforgottenIDs checks which IDs are to be deleted from the ID log when
// it's open again: that of a kept packet if it couldn't be written, as it may
// be there all the same, but not if it couldn't be looked up: it can be the
// one of a packet that is done with.
func TestUnforgottenIDs(t *testing.T) {
	_, exit := setupRoundTrip(t)
	actAs(t, exit, true)
	packet := encodeTestMsg([]byte("To: alice@example.invalid\n\nhi\n"), exit)
	for _, tt := range []struct {
		what string
		fail func()
		want int
	}{
		{"write", func() { idLogReadOnly(t) }, 1},
		{"read", func() { IDDb.Close() }, 0},
	} {
		unforgotten = nil
		tt.fail()
		if err := decodeMsg(packet, exit.secring); !errors.Is(err, errPoolWrite) {
			t.Errorf("failed %s: the packet isn't kept: %v", tt.what, err)
		}
		if len(unforgotten) != tt.want {
			t.Errorf("failed %s: %d IDs to forget, want %d", tt.what, len(unforgotten), tt.want)
		}
	}
}
