package main

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/crooks/yamn/keymgr"
)

// newTestSecring returns a secret keyring set up from cfg, as loopServer
// does.
func newTestSecring() *keymgr.Secring {
	s := keymgr.NewSecring(cfg.Files.Secring, cfg.Files.Pubkey)
	s.SetName("test")
	s.SetAddress("test@remailer.invalid")
	s.SetValidity(14, 28)
	s.SetVersion(version)
	return s
}

// restart reads the keyrings again, as a restarted remailer does, and runs
// the startup key checks.
func restart(t *testing.T) *keymgr.Secring {
	t.Helper()
	r := newTestSecring()
	if err := r.ImportSecring(); err != nil {
		t.Fatal(err)
	}
	startupKeys(r)
	return r
}

// TestStartupKeysAdvertisedNotInSecring checks that a key.txt advertising a
// key the secret keyring doesn't have is replaced at startup, even though
// another key is active.
func TestStartupKeysAdvertisedNotInSecring(t *testing.T) {
	setupTestConfig(t)
	s := newTestSecring()
	pubA, secA := eccGenerate()
	idA := s.Insert(pubA, secA)
	s.WriteSecret(idA)
	// A crash between writing the public and the secret key of B.
	pubB, secB := eccGenerate()
	idB := s.Insert(pubB, secB)
	s.WritePublic(pubB, idB)

	r := restart(t)
	adv, err := r.CheckAdvertised()
	if err != nil {
		t.Fatalf("after startup: %s", err)
	}
	if adv == idB || adv == idA {
		t.Errorf("advertising %s, expected a new key", adv)
	}
	// The new key's secret is on disk.
	if _, err := restart(t).GetSK(adv); err != nil {
		t.Errorf("new key not in secring.mix: %s", err)
	}
}

// TestStartupKeysPublicKeyMismatch checks that key.txt is replaced when its
// public key doesn't belong to the secret key of the same keyid.
func TestStartupKeysPublicKeyMismatch(t *testing.T) {
	setupTestConfig(t)
	s := newTestSecring()
	pubA, secA := eccGenerate()
	idA := s.Insert(pubA, secA)
	s.WriteSecret(idA)
	s.WritePublic(pubA, idA)
	pubB, _ := eccGenerate()
	b, _ := os.ReadFile(cfg.Files.Pubkey)
	b = []byte(strings.Replace(string(b), hex.EncodeToString(pubA), hex.EncodeToString(pubB), 1))
	os.WriteFile(cfg.Files.Pubkey, b, 0600)

	r := newTestSecring()
	r.ImportSecring()
	if _, err := r.CheckAdvertised(); err == nil || !strings.Contains(err.Error(), "doesn't match") {
		t.Fatalf("mismatch not detected: %v", err)
	}
	startupKeys(r)
	if adv, err := r.CheckAdvertised(); err != nil || adv == idA {
		t.Errorf("after startup: advertising %s, %v", adv, err)
	}
}

// TestStartupKeysKeepsGoodKey checks that a valid advertised key is kept.
func TestStartupKeysKeepsGoodKey(t *testing.T) {
	setupTestConfig(t)
	s := newTestSecring()
	pub, sec := eccGenerate()
	id := s.Insert(pub, sec)
	s.WriteSecret(id)
	s.WritePublic(pub, id)
	r := restart(t)
	if adv, err := r.CheckAdvertised(); err != nil || adv != id || r.Count() != 1 {
		t.Errorf("advertising %s (%v), %d keys; want %s and 1 key", adv, err, r.Count(), id)
	}
}

// TestGenerateKeypairSecretFirst checks that the secret key is stored
// before the public key is advertised: if writing key.txt fails, the
// secret is already in secring.mix.
func TestGenerateKeypairSecretFirst(t *testing.T) {
	setupTestConfig(t)
	// key.txt can't be written.
	if err := os.Mkdir(cfg.Files.Pubkey, 0700); err != nil {
		t.Fatal(err)
	}
	s := newTestSecring()
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected WritePublic to fail")
			}
		}()
		generateKeypair(s)
	}()
	ids := s.ListKeyids()
	r := newTestSecring()
	r.ImportSecring()
	if len(ids) != 1 || r.Count() != 1 {
		t.Fatalf("secring.mix has %d keys, want the generated one", r.Count())
	}
	if _, err := r.GetSK(ids[0]); err != nil {
		t.Error(err)
	}
}

// TestEnsureKeyAdvertised checks the midnight key check of a running
// remailer: after a clock correction key.txt can advertise a key that is
// expired or about to, while another one is active.
func TestEnsureKeyAdvertised(t *testing.T) {
	for _, tt := range []struct {
		behind int    // days the clock was behind when the key was made
		want   string // what CheckAdvertised says about it
	}{{20, "expired"}, {13, "expires"}, {5, ""}} {
		setupTestConfig(t)
		s := newTestSecring()
		pubA, secA := eccGenerate()
		idA := s.Insert(pubA, secA)
		s.WriteSecret(idA)
		a, err := os.ReadFile(cfg.Files.Secring)
		if err != nil {
			t.Fatal(err)
		}
		pubB, secB := eccGenerate()
		idB := s.Insert(pubB, secB)
		s.WriteSecret(idB)
		s.WritePublic(pubB, idB)
		both, err := os.ReadFile(cfg.Files.Secring)
		if err != nil {
			t.Fatal(err)
		}
		b := string(both[len(a):])
		now := time.Now().UTC()
		for _, days := range []int{14, 0} {
			b = strings.Replace(b, now.AddDate(0, 0, days).Format("2006-01-02"),
				now.AddDate(0, 0, days-tt.behind).Format("2006-01-02"), 1)
		}
		if err := os.WriteFile(cfg.Files.Secring, append(a, b...), 0600); err != nil {
			t.Fatal(err)
		}

		r := newTestSecring()
		if err := r.ImportSecring(); err != nil {
			t.Fatal(err)
		}
		_, err = r.CheckAdvertised()
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Fatalf("%d days behind: advertised key: %v, want %q", tt.behind, err, tt.want)
		}
		if made := ensureKey(r); made != (tt.want != "") {
			t.Errorf("%d days behind: new key generated: %t", tt.behind, made)
		}
		adv, err := r.CheckAdvertised()
		if err != nil || adv == idA || (adv == idB) != (tt.want == "") {
			t.Errorf("%d days behind: advertising %s, %v", tt.behind, adv, err)
		}
		if ensureKey(r) {
			t.Errorf("%d days behind: another new key generated", tt.behind)
		}
	}
}

// TestHourlyKeyCheck checks that the next key is made when it's time, not at
// midnight only, and that the check comes again if that failed.
func TestHourlyKeyCheck(t *testing.T) {
	setupTestConfig(t)
	s := newTestSecring()
	pub, sec := eccGenerate()
	first := s.Insert(pub, sec)
	s.WriteSecret(first)
	s.WritePublic(pub, first)
	hourlyKeyCheck(s)
	if s.Count() != 1 {
		t.Fatal("a new key though the first one is good")
	}
	// A disk error for the moment: a directory can't be read like a file.
	pubkey := cfg.Files.Pubkey
	cfg.Files.Pubkey = t.TempDir()
	unreadable := newTestSecring()
	unreadable.Insert(pub, sec)
	hourlyKeyCheck(unreadable)
	startupKeys(unreadable)
	if n := unreadable.Count(); n != 1 {
		t.Errorf("%d keys: a new one because key.txt couldn't be read", n)
	}
	cfg.Files.Pubkey = pubkey
	// As if key.txt had another key, or an old one.
	if err := os.WriteFile(cfg.Files.Pubkey, []byte("nothing\n"), 0600); err != nil {
		t.Fatal(err)
	}
	blocked := cfg.Files.Pubkey + ".tmp"
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0700); err != nil {
		t.Fatal(err)
	}
	hourlyKeyCheck(s)
	if _, err := s.CheckAdvertised(); err == nil {
		t.Fatal("key.txt was written")
	}
	if err := os.RemoveAll(blocked); err != nil {
		t.Fatal(err)
	}
	hourlyKeyCheck(s)
	if id, err := s.CheckAdvertised(); err != nil || id == first {
		t.Errorf("advertising %s (error %v), want a new key", id, err)
	}
}

// TestDailyKeyCheck checks that old keys go when a day ends in UTC, wherever the
// remailer is.
func TestDailyKeyCheck(t *testing.T) {
	setupTestConfig(t)
	cet := time.FixedZone("CET", 3600)
	day := 14
	for _, tt := range []struct {
		now  time.Time
		want int // keys: a check makes one if there is none
	}{{time.Date(2026, 12, 15, 0, 30, 0, 0, cet), 0}, {time.Date(2026, 12, 15, 1, 0, 0, 0, cet), 1}} {
		s := newTestSecring()
		dailyKeyCheck(s, &day, tt.now)
		if n := s.Count(); n != tt.want {
			t.Errorf("%s: %d keys, want %d", tt.now, n, tt.want)
		}
		if tt.want == 0 {
			continue
		}
		// The settings have changed, and key.txt couldn't be read at the start.
		want, err := os.ReadFile(cfg.Files.Pubkey)
		if err != nil {
			t.Fatal(err)
		}
		version := " " + strings.Fields(string(want))[3] + " "
		if err := os.WriteFile(cfg.Files.Pubkey, bytes.Replace(want, []byte(version), []byte(" old "), 1), 0600); err != nil {
			t.Fatal(err)
		}
		dailyKeyCheck(s, &day, tt.now.AddDate(0, 0, 1))
		if got, err := os.ReadFile(cfg.Files.Pubkey); err != nil || !bytes.Equal(got, want) || s.Count() != 1 {
			t.Errorf("%d keys, key.txt is %q (error %v), want %q", s.Count(), got, err, want)
		}
	}
}

// TestDiskErrorAtMidnight checks that a remailer that can't write its key
// files at midnight goes on with those it has.
func TestDiskErrorAtMidnight(t *testing.T) {
	setupTestConfig(t)
	s := newTestSecring()
	pub, sec := eccGenerate()
	id := s.Insert(pub, sec)
	s.WriteSecret(id)
	s.WritePublic(pub, id)
	want, err := os.ReadFile(cfg.Files.Pubkey)
	if err != nil {
		t.Fatal(err)
	}
	// Directories in the place of the new files.
	for _, name := range []string{cfg.Files.Secring + ".new", cfg.Files.Pubkey + ".tmp"} {
		if err := os.MkdirAll(filepath.Join(name, "x"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, task := range []func(){func() { ensureKey(s) }, func() { generateKeypair(s) }} {
		failed := true
		maintain("The key check", func() { task(); failed = false })
		if !failed {
			t.Error("the files were written")
		}
	}
	if !dbFailed {
		t.Error("the databases aren't opened again: a midnight task can have failed to write them")
	}
	if got, err := os.ReadFile(cfg.Files.Pubkey); err != nil || !bytes.Equal(got, want) {
		t.Errorf("key.txt is %q (error %v), want the old one", got, err)
	}
	r := newTestSecring()
	if err := r.ImportSecring(); err != nil {
		t.Fatal(err)
	}
	if adv, err := r.CheckAdvertised(); err != nil || adv != id {
		t.Errorf("after a restart: advertising %s (error %v), want %s", adv, err, id)
	}
}
