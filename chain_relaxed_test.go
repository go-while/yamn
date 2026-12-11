package main

import "testing"

// TestChainRelaxedKeepsDistance checks that a remailer that relaxes the
// latency and uptime criteria (no remailer meets them) still keeps
// stats.distance, so a dummy doesn't go through one remailer twice in a row.
func TestChainRelaxedKeepsDistance(t *testing.T) {
	setupRandomExits(t)
	if err := Pubring.ImportStats(); err != nil {
		t.Fatal(err)
	}
	oldRemailer := flag.Remailer
	flag.Remailer = true
	t.Cleanup(func() { flag.Remailer = oldRemailer })
	cfg.Stats.Distance = 2
	cfg.Stats.Minrel, cfg.Stats.Relfinal = 101, 101 // nobody qualifies
	for range 50 {
		got, err := makeChain([]string{"*", "*"})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0] == got[1] {
			t.Fatalf("got %q, want two different remailers", got)
		}
	}
}
