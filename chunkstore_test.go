package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// TestDuplicateChunkKeepsFirst checks that a second copy of a chunk (same
// message ID, another packet ID) is dropped: the first copy is assembled and
// no chunk file is left behind.
func TestDuplicateChunkKeepsFirst(t *testing.T) {
	pool := setupChunkDb(t)
	first := testFinal(1, 2)
	dup := testFinal(1, 2)
	dup.messageID = first.messageID
	second := testFinal(2, 2)
	second.messageID = first.messageID
	if err := smtpMethod([]byte("part one|"), first); err != nil {
		t.Fatal(err)
	}
	smtpMethod([]byte("part one again|"), dup)
	if n := len(poolFiles(t, pool, "p")); n != 1 {
		t.Errorf("a duplicate chunk should not be stored, %d chunk files", n)
	}
	if err := smtpMethod([]byte("part two"), second); err != nil {
		t.Fatal(err)
	}
	if n := len(poolFiles(t, pool, "p")); n != 0 {
		t.Errorf("%d orphaned chunk files left after assembly", n)
	}
	delivered := poolFiles(t, pool, "m")
	if len(delivered) != 1 || !bytes.HasSuffix(delivered[0], []byte("\npart one|part two")) {
		t.Errorf("the first copy of the chunk should be assembled, got %q", delivered)
	}
}

// TestChunkExpiryNotExtended checks that later chunks of a message don't
// move the expiry date of its record.
func TestChunkExpiryNotExtended(t *testing.T) {
	setupChunkDb(t)
	first := testFinal(1, 3)
	second := testFinal(2, 3)
	second.messageID = first.messageID
	ChunkDb.SetExpire(2)
	if err := smtpMethod([]byte("one"), first); err != nil {
		t.Fatal(err)
	}
	ChunkDb.SetExpire(60)
	if err := smtpMethod([]byte("two"), second); err != nil {
		t.Fatal(err)
	}
	record, err := ChunkDb.db.Get(first.getMessageID(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stamp, _ := chunkItems(record)
	if want := time.Now().Add(2 * 24 * time.Hour).Format("20060102"); stamp != want {
		t.Errorf("record expires %s, want %s (set by the first chunk)", stamp, want)
	}
}

// TestPartialChunkLimit checks that remailer.chunk_limit caps the partial
// chunks kept: a chunk completing a message is accepted at the limit, and
// another chunk drops the oldest other partial message instead of being
// refused (Y-71).
func TestPartialChunkLimit(t *testing.T) {
	pool := setupChunkDb(t)
	cfg.Remailer.ChunkLimit = 3
	a1, a2, a3 := testFinal(1, 3), testFinal(2, 3), testFinal(3, 3)
	a2.messageID, a3.messageID = a1.messageID, a1.messageID
	b1, b2 := testFinal(1, 3), testFinal(2, 3)
	b2.messageID = b1.messageID
	c1, d1 := testFinal(1, 3), testFinal(1, 3)
	for _, f := range []*slotFinal{a1, a2, b1} {
		if err := smtpMethod([]byte("chunk"), f); err != nil {
			t.Fatal(err)
		}
	}
	if err := smtpMethod([]byte("chunk"), a3); err != nil {
		t.Errorf("a chunk completing a message should be accepted at the limit: %s", err)
	}
	if n := len(poolFiles(t, pool, "m")); n != 1 {
		t.Errorf("the completed message should be assembled, %d pooled", n)
	}
	// b1, c1, d1: the limit again.
	for _, f := range []*slotFinal{c1, d1} {
		if err := smtpMethod([]byte("chunk"), f); err != nil {
			t.Fatal(err)
		}
	}
	if err := smtpMethod([]byte("chunk"), b2); err != nil {
		t.Errorf("a chunk at chunk_limit should drop an older partial message: %s", err)
	}
	if n := len(poolFiles(t, pool, "p")); n != 3 {
		t.Errorf("expected 3 stored chunks, got %d", n)
	}
	if items := ChunkDb.Get(b1.getMessageID(), 3); countEmpty(items) != 1 {
		t.Errorf("message b should keep both its chunks, got %q", items)
	}
}

// TestPartialChunkLimitOrphans checks that chunk files without a record
// cost no partial message: one that wouldn't make room isn't dropped.
func TestPartialChunkLimitOrphans(t *testing.T) {
	pool := setupChunkDb(t)
	cfg.Remailer.ChunkLimit = 3
	a1, b1 := testFinal(1, 3), testFinal(1, 3)
	for _, f := range []*slotFinal{a1, b1} {
		if err := smtpMethod([]byte("chunk"), f); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"porphan1", "porphan2"} {
		if err := os.WriteFile(filepath.Join(pool, name), []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := smtpMethod([]byte("chunk"), testFinal(1, 3)); err == nil {
		t.Error("a chunk should be refused when dropping one message isn't enough")
	}
	for _, f := range []*slotFinal{a1, b1} {
		if items := ChunkDb.Get(f.getMessageID(), 3); countEmpty(items) != 2 {
			t.Errorf("no partial message should be dropped for a refused chunk, got %q", items)
		}
	}
}

// TestEvictMostIncomplete checks that among messages of the same day the
// one missing the most chunks is dropped.
func TestEvictMostIncomplete(t *testing.T) {
	setupChunkDb(t)
	cfg.Remailer.ChunkLimit = 3
	a1, a2, b1, c1 := testFinal(1, 3), testFinal(2, 3), testFinal(1, 3), testFinal(1, 3)
	a2.messageID = a1.messageID
	for _, f := range []*slotFinal{a1, a2, b1} {
		if err := smtpMethod([]byte("chunk"), f); err != nil {
			t.Fatal(err)
		}
	}
	if err := smtpMethod([]byte("chunk"), c1); err != nil {
		t.Fatal(err)
	}
	if items := ChunkDb.Get(a1.getMessageID(), 3); countEmpty(items) != 1 {
		t.Errorf("the nearly complete message should stay, got %q", items)
	}
	if items := ChunkDb.Get(b1.getMessageID(), 3); countEmpty(items) != 3 {
		t.Errorf("the message missing the most chunks should be dropped, got %q", items)
	}
}

// TestEvict1Of2DoesNotPinLargeMessage checks that same-day eviction compares
// stored chunk count and oldest chunk mtime rather than missing chunk count,
// so older 1-of-2 partials cannot pin a newer 1-of-5 partial message (Y-F1).
func TestEvict1Of2DoesNotPinLargeMessage(t *testing.T) {
	pool := setupChunkDb(t)
	cfg.Remailer.ChunkLimit = 3
	small := []*slotFinal{testFinal(1, 2), testFinal(1, 2), testFinal(1, 2)}
	for _, f := range small {
		if err := smtpMethod([]byte("chunk"), f); err != nil {
			t.Fatal(err)
		}
	}
	entries, err := os.ReadDir(pool)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-10 * time.Second)
	for _, e := range entries {
		if len(e.Name()) > 0 && e.Name()[0] == 'p' {
			if err := os.Chtimes(filepath.Join(pool, e.Name()), old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	legit := testFinal(1, 5)
	if err := smtpMethod([]byte("chunk"), legit); err != nil {
		t.Fatal(err)
	}
	if err := smtpMethod([]byte("chunk"), testFinal(1, 2)); err != nil {
		t.Fatal(err)
	}
	if items := ChunkDb.Get(legit.getMessageID(), 5); countEmpty(items) != 4 {
		t.Errorf("newer 1-of-5 message should stay, got %q", items)
	}
	evicted := 0
	for _, f := range small {
		if items := ChunkDb.Get(f.getMessageID(), 2); countEmpty(items) == 2 {
			evicted++
		}
	}
	if evicted == 0 {
		t.Errorf("expected an older 1-of-2 partial to be evicted")
	}
}

// TestPartialChunkLimitNothingToDrop checks that a chunk is still refused
// when the stored chunks belong to no other message.
func TestPartialChunkLimitNothingToDrop(t *testing.T) {
	pool := setupChunkDb(t)
	cfg.Remailer.ChunkLimit = 1
	if err := os.WriteFile(filepath.Join(pool, "porphan"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := smtpMethod([]byte("chunk"), testFinal(1, 3)); err == nil {
		t.Error("a chunk beyond chunk_limit should be refused when nothing can be dropped")
	}
}
