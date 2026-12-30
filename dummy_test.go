package main

import (
	"bytes"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
		dummy("*")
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
		dummy("*")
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

// TestInjectDummyFirstHop checks that --dummy goes to the first hop that
// messages go to, if the chain names it: anyone who sees the client's
// connections would know the dummies otherwise.
func TestInjectDummyFirstHop(t *testing.T) {
	_, exits := setupRandomExits(t)
	cfg.Urls.Fetch = false
	cfg.Stats.Numcopies = 2
	flag.NoDummy = true
	for _, tt := range []struct {
		config, chain string
		want          string
	}{
		{exits[0].name + ",*,*", "", exits[0].address},
		{"*,*", exits[1].name + ",*", exits[1].address},
	} {
		cfg.Stats.Chain, flag.Chain = tt.config, tt.chain
		cfg.Files.Pooldir = t.TempDir()
		for range 10 {
			injectDummy()
		}
		files := poolFiles(t, cfg.Files.Pooldir, "m")
		if len(files) != 20 {
			t.Errorf("%d dummies, want 20", len(files))
		}
		for _, f := range files {
			if !bytes.Contains(f, []byte("\nTo: "+tt.want+"\n")) {
				t.Fatalf("stats.chain %q, --chain %q: a dummy doesn't go to %s", tt.config, tt.chain, tt.want)
			}
		}
	}
	// Its key can have expired, if the configuration allows that for messages.
	expireKey(t, cfg.Files.Pubring, exits[0].address)
	cfg.Stats.UseExpired = true
	cfg.Stats.Chain, flag.Chain = exits[0].name+",*", ""
	cfg.Files.Pooldir = t.TempDir()
	injectDummy()
	if n := len(poolFiles(t, cfg.Files.Pooldir, "m")); n != 2 {
		t.Errorf("%d dummies with stats.use_expired, want 2", n)
	}
}

// expireKey sets the dates of the key for address in a keyring file to years ago.
func expireKey(t *testing.T, file, address string) {
	t.Helper()
	keyring, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(string(keyring), "\n")
	for i, line := range lines {
		if f := strings.Fields(line); len(f) == 7 && f[1] == address {
			f[5], f[6] = "2020-01-01", "2020-01-14"
			lines[i] = strings.Join(f, " ")
		}
	}
	if err := os.WriteFile(file, []byte(strings.Join(lines, "\n")), 0600); err != nil {
		t.Fatal(err)
	}
}

// TestDummyAfterFinal checks that a remailer adds dummies after messages that end
// with it or leave for a random exit, not only after those it forwards, but none
// after a dummy.
func TestDummyAfterFinal(t *testing.T) {
	middle, exits := setupRandomExits(t)
	if err := Pubring.ImportStats(); err != nil {
		t.Fatal(err)
	}
	const n = 60 // no dummy after so many: one in two million
	for _, tt := range []struct {
		name   string
		r      *testRemailer
		exit   bool
		method int
		pooled bool
	}{
		{"exit", exits[0], true, 0, true},
		{"random hop", middle, false, 0, true},
		{"dummy", exits[0], true, 255, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			flag.NoDummy = true
			var packets [][]byte
			for range n {
				final := newSlotFinal()
				final.setDeliveryMethod(tt.method)
				packet, err := encodeMsg([]byte("To: a@example.invalid\n\nhi\n"), []string{tt.r.address}, *final)
				if err != nil {
					t.Fatal(err)
				}
				packets = append(packets, packet)
			}
			pool := actAs(t, tt.r, tt.exit)
			flag.NoDummy = false
			t.Cleanup(func() { flag.NoDummy = true })
			for _, p := range packets {
				if err := decodeMsg(p, tt.r.secring); err != nil {
					t.Fatal(err)
				}
			}
			got := len(poolFilesNames(t, pool, "m"))
			if tt.pooled && (got <= n || got > n+n/2) || !tt.pooled && got != 0 {
				t.Errorf("%d packets gave %d messages in the pool", n, got)
			}
		})
	}
}
