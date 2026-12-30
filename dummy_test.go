package main

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"
)

// TestDummyIgnoresChain checks that a dummy takes a random chain, not the
// one given with --chain for the real message.
func TestDummyIgnoresChain(t *testing.T) {
	_, exits := setupRandomExits(t)
	if err := Pubring.ImportStats(); err != nil {
		t.Fatal(err)
	}
	cfg.Files.Pooldir = t.TempDir()
	flag.Chain = exits[0].address
	// With --chain followed, every dummy would go to exita.  With a random
	// first hop, all 40 going there is very unlikely (at most 1/2 per dummy).
	for range 40 {
		dummy()
	}
	others := 0
	for _, f := range poolFiles(t, cfg.Files.Pooldir, "m") {
		if !bytes.Contains(f, []byte("\nTo: "+exits[0].address+"\n")) {
			others++
		}
	}
	if others == 0 {
		t.Errorf("All dummies went to %s, the --chain of the message", exits[0].address)
	}
}

// TestRemailerDummies checks that a remailer's dummies don't use its own
// address: clients' messages hardly ever go straight back to a remailer that
// sent them, so the next hop would know them.
func TestRemailerDummies(t *testing.T) {
	middle, _ := setupRandomExits(t)
	if err := Pubring.ImportStats(); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		chain, err := makeChain([]string{"*", "*"}, middle.address)
		if err != nil {
			t.Fatal(err)
		}
		if slices.Contains(chain, middle.address) {
			t.Fatalf("chain %q", chain)
		}
	}
	cfg.Files.Pooldir = t.TempDir()
	cfg.Remailer.Address = middle.address
	flag.Remailer = true
	for range 50 {
		dummy()
	}
	files := poolFiles(t, cfg.Files.Pooldir, "m")
	if len(files) != 50 {
		t.Errorf("%d dummies, want 50", len(files))
	}
	for _, f := range files {
		if bytes.Contains(f, []byte("\nTo: "+middle.address+"\n")) {
			t.Fatal("a dummy goes from the remailer to itself")
		}
	}
}

// TestInjectDummyCount checks that --dummy sends as many packets as a short
// message does.
func TestInjectDummyCount(t *testing.T) {
	setupRandomExits(t)
	cfg.Urls.Fetch = false
	cfg.Stats.Numcopies = 2
	for _, noDummy := range []bool{true, false} {
		flag.NoDummy = noDummy
		counts := make(map[int]int)
		for range 40 {
			cfg.Files.Pooldir = filepath.Join(t.TempDir(), "pool") // a new client has none
			injectDummy()
			counts[len(poolFiles(t, cfg.Files.Pooldir, "m"))]++
		}
		// 80 of 256 messages have a dummy of their own.
		if counts[2]+counts[3] != 40 || (counts[3] > 0) == noDummy {
			t.Errorf("nodummy %v: numbers of packets %v", noDummy, counts)
		}
	}
}
