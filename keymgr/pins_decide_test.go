package keymgr

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// pinImport imports keyrings one after the other with the same pin file.
type pinImport struct {
	t                   *testing.T
	pubFile, pinFile    string
	alpha, forged, beta testKey
	events              []PinEvent // of the last import
}

func newPinImport(t *testing.T) *pinImport {
	t.Helper()
	day := func(d int) string { return time.Now().UTC().AddDate(0, 0, d).Format(date_format) }
	dir := t.TempDir()
	return &pinImport{
		t: t, pubFile: filepath.Join(dir, "pubring.mix"), pinFile: filepath.Join(dir, "keypins.json"),
		alpha:  testKey{name: "alpha", addr: "alpha@example.org", seed: 40, from: day(-2), to: day(12)},
		forged: testKey{name: "alpha", addr: "alpha@example.org", seed: 41, from: day(-1), to: day(13)},
		beta:   testKey{name: "beta", addr: "beta@example.org", seed: 42, from: day(-2), to: day(12)},
	}
}

// load imports a keyring of keys and returns the address and key in use for
// alpha, or "".
func (pi *pinImport) load(keys ...testKey) string {
	pi.t.Helper()
	if err := os.WriteFile(pi.pubFile, testPubring(keys...), 0644); err != nil {
		pi.t.Fatal(err)
	}
	p := NewPubring(pi.pubFile, filepath.Join(pi.t.TempDir(), "mlist2.txt"))
	p.SetPinning(pi.pinFile, PinHold)
	if err := p.ImportPubring(); err != nil {
		pi.t.Fatal(err)
	}
	pi.events = p.PinEvents()
	r, err := p.Get("alpha")
	if err != nil {
		return ""
	}
	return uses(testKey{addr: r.Address, seed: r.PK[0]})
}

// TestPinnedNameWins checks that a second entry with a remailer's name, or
// for its address, doesn't take a pinned remailer out of use. Without a pin
// neither is used.
func TestPinnedNameWins(t *testing.T) {
	pi := newPinImport(t)
	impostor := pi.alpha
	impostor.addr, impostor.seed = "alpha@evil.example", 43
	alias := pi.alpha
	alias.name, alias.seed = "omega", 44

	if got := pi.load(pi.alpha, impostor); got != "" {
		t.Errorf("without a pin %s is used", got)
	}
	if got := pi.load(pi.alpha); got != uses(pi.alpha) {
		t.Fatalf("first import uses %q", got)
	}
	for name, keys := range map[string][]testKey{
		"impostor last": {pi.alpha, impostor}, "impostor first": {impostor, pi.alpha},
		"alias last": {pi.alpha, alias}, "alias first": {alias, pi.alpha},
	} {
		if got := pi.load(keys...); got != uses(pi.alpha) {
			t.Errorf("%s: %q is used, want the pinned %q", name, got, uses(pi.alpha))
		}
	}
}

// pins changes the pin file as f does, after moving its times back by age.
func (pi *pinImport) pins(age time.Duration, f func(*PinStore) error) error {
	pi.t.Helper()
	s, err := LoadPins(pi.pinFile)
	if err != nil {
		pi.t.Fatal(err)
	}
	for _, p := range s.Pins {
		p.LastSeen = p.LastSeen.Add(-age)
		if !p.NewSince.IsZero() {
			p.NewSince = p.NewSince.Add(-age)
		}
	}
	for _, h := range s.Held {
		h.Since, h.LastSighting, h.LastSeen = h.Since.Add(-age), h.LastSighting.Add(-age), h.LastSeen.Add(-age)
	}
	if err := f(s); err != nil {
		return err
	}
	return s.Save()
}

// TestPinRejectStays checks that a refused key stays refused when another
// change comes and goes, and that this other one isn't accepted by itself
// either: somebody is feeding the pinger wrong keys.
func TestPinRejectStays(t *testing.T) {
	pi := newPinImport(t)
	other := pi.forged
	other.seed = 45
	aDayLater := func() {
		if err := pi.pins(25*time.Hour, func(*PinStore) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	pi.load(pi.alpha)
	pi.load(pi.forged)
	err := pi.pins(0, func(s *PinStore) error {
		_, err := s.Reject("alpha")
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	pi.load(other)
	pi.load(pi.forged)
	aDayLater()
	if got := pi.load(pi.forged); got != "" {
		t.Errorf("the refused key is used after another change: %s", got)
	}
	pi.load(other)
	aDayLater()
	if got := pi.load(other); got != "" {
		t.Errorf("after the refusal another unexpected key was accepted: %s", got)
	}
	// The pinned key coming back is fine.
	if got := pi.load(pi.alpha); got != uses(pi.alpha) {
		t.Errorf("%q is used, want the pinned key", got)
	}
}

// TestPinAcceptNamesOne checks that --pin-accept doesn't pick one of several
// held changes by itself, and that a key ID names one.
func TestPinAcceptNamesOne(t *testing.T) {
	pi := newPinImport(t)
	moved := pi.alpha
	moved.addr, moved.seed = "alpha@evil.example", 46
	pi.load(pi.alpha)
	pi.load(pi.forged)
	pi.load(moved)
	accept := func(ref string) error {
		return pi.pins(0, func(s *PinStore) error {
			_, err := s.Accept(ref, time.Now())
			return err
		})
	}
	if err := accept("alpha"); err == nil {
		t.Fatal("one of two held changes was accepted by the remailer's name")
	}
	// A refused one counts too: it may be the one that is meant.
	err := pi.pins(0, func(s *PinStore) error {
		_, err := s.Reject(moved.keyid())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := accept("alpha"); err == nil {
		t.Fatal("the other of two changes was accepted after one was refused")
	}
	if err := accept(pi.forged.keyid()); err != nil {
		t.Fatal(err)
	}
	if got := pi.load(pi.forged); got != uses(pi.forged) {
		t.Errorf("%q is used, want the accepted key", got)
	}
}

// TestPinAcceptKeyidOnly checks that a key ID which isn't held doesn't accept a
// remailer that is listed with it as its name.
func TestPinAcceptKeyidOnly(t *testing.T) {
	pi := newPinImport(t)
	renamed := pi.alpha
	renamed.name, renamed.seed = pi.forged.keyid(), 47
	pi.load(pi.alpha)
	pi.load(renamed)
	err := pi.pins(0, func(s *PinStore) error {
		if len(s.Held) != 1 {
			t.Fatalf("%d changes are held, want the new name", len(s.Held))
		}
		_, err := s.Accept(pi.forged.keyid(), time.Now())
		return err
	})
	if err == nil {
		t.Error("the change was accepted by a name that looks like a key ID")
	}
}

// TestPinAcceptTwoMoves checks that a remailer is in use after two changes of
// its address were accepted one after the other.  With the same key, only
// the address says which one is meant.
func TestPinAcceptTwoMoves(t *testing.T) {
	pi := newPinImport(t)
	first, second := pi.alpha, pi.alpha
	first.addr = "alpha@first.example"
	second.addr = "alpha@second.example"
	pi.load(pi.alpha)
	pi.load(first)
	pi.load(second)
	err := pi.pins(0, func(s *PinStore) error {
		if _, err := s.Accept(pi.alpha.keyid(), time.Now()); err == nil {
			return errors.New("one of two moves was accepted by the key ID they share")
		}
		if _, err := s.Accept(first.addr, time.Now()); err != nil {
			return err
		}
		_, err := s.Accept(second.addr, time.Now())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := pi.load(second); got != uses(second) {
		t.Errorf("%q is used, want the address accepted last", got)
	}
}

// later moves the times in the pin file back by age.
func (pi *pinImport) later(age time.Duration) {
	pi.t.Helper()
	if err := pi.pins(age, func(*PinStore) error { return nil }); err != nil {
		pi.t.Fatal(err)
	}
}

// TestPinExpiryDate checks what a wrong expiry date for the pinned key does: a
// late one that is listed only once doesn't change the pin, nor does an early
// one that stays, and an early one that was pinned first is replaced after a
// day.
func TestPinExpiryDate(t *testing.T) {
	day := func(d int) string { return time.Now().UTC().AddDate(0, 0, d).Format(date_format) }
	// The next key of a remailer whose key ends tomorrow is used at once, also
	// after a keyring gave a date far ahead.
	pi := newPinImport(t)
	ends, wrong, next := pi.alpha, pi.alpha, pi.alpha
	ends.to = day(1)
	wrong.to = "2099-01-01"
	next.seed, next.from = 49, day(0)
	pi.load(ends)
	pi.load(wrong)
	pi.load(ends)
	if got := pi.load(next); got != uses(next) {
		t.Errorf("after a wrong late date %q is used, want the next key", got)
	}

	// With too early a date any new key would pass as a rotation.
	pi = newPinImport(t)
	pi.load(ends)
	pi.load(pi.alpha)
	pi.later(25 * time.Hour)
	pi.load(pi.alpha)
	if got := pi.load(pi.forged); got != "" {
		t.Errorf("an unexpected key is used at once: %s", got)
	}
	pi = newPinImport(t)
	early := pi.alpha
	early.to = day(1)
	pi.load(pi.alpha)
	for range 2 {
		pi.load(early)
		if !slices.ContainsFunc(pi.events, func(e PinEvent) bool { return e.Warn && strings.Contains(e.Msg, early.to) }) {
			t.Errorf("no warning about another expiry date: %v", pi.events)
		}
		pi.later(25 * time.Hour)
	}
	if got := pi.load(pi.forged); got != "" {
		t.Errorf("an unexpected key is used at once after a wrong early date: %s", got)
	}
}

// TestPinRefusedPublished checks that a refusal lasts as long as the change
// is published, also while the pinned entry hides it.
func TestPinRefusedPublished(t *testing.T) {
	pi := newPinImport(t)
	impostor := pi.alpha
	impostor.addr, impostor.seed = "alpha@evil.example", 50
	pi.load(pi.alpha)
	pi.load(impostor)
	err := pi.pins(0, func(s *PinStore) error {
		_, err := s.Reject(impostor.keyid())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		pi.later(20 * 24 * time.Hour)
		if got := pi.load(pi.alpha, impostor); got != uses(pi.alpha) {
			t.Fatalf("%q is used, want the pinned remailer", got)
		}
	}
	// Then the real one is gone for more than a day.
	for range 3 {
		if got := pi.load(impostor); got != "" {
			t.Fatalf("the refused remailer %q is used", got)
		}
		pi.later(25 * time.Hour)
	}
}
