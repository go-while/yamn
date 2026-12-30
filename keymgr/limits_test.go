package keymgr

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// madeUp returns n valid keys for remailers that don't exist.
func madeUp(prefix string, n int, from, to string) (keys []testKey) {
	for i := range n {
		name := fmt.Sprintf("%s%d", prefix, i)
		keys = append(keys, testKey{name: name, addr: name + "@example.org", seed: byte(i), from: from, to: to})
	}
	return
}

// TestKeyringLimits checks that a keyring or stats file with far more
// remailers than there can be is refused, and a key whose version or
// capabilities are too long or not printable ignored.
func TestKeyringLimits(t *testing.T) {
	pi := newPinImport(t)
	from, to := pi.alpha.from, pi.alpha.to
	if err := CheckPubring(testPubring(madeUp("r", 1000, from, to)...)); err != nil {
		t.Errorf("1000 keys: %s", err)
	}
	if err := CheckPubring(testPubring(madeUp("r", 1001, from, to)...)); err == nil {
		t.Error("a keyring of 1001 keys is accepted")
	}
	// The import of a keyring reads its expired keys too.
	expired := append(madeUp("old", 1, "2020-01-01", "2020-01-15"), madeUp("r", 1000, from, to)...)
	if err := CheckPubring(testPubring(expired...)); err == nil {
		t.Error("a keyring of 1000 valid keys and an expired one is accepted")
	}
	if res := merge(1, PingerFiles{Name: "a", Pubring: testPubring(madeUp("a", 600, "", "")...)},
		PingerFiles{Name: "b", Pubring: testPubring(madeUp("b", 600, "", "")...)}); res.Pubring != nil {
		t.Error("two keyrings are merged into one of 1200 keys")
	}
	rows := make([]string, 1001)
	for i := range rows {
		rows[i] = fmt.Sprintf("r%d 10 100", i)
	}
	if err := CheckStats(testStats(time.Hour, rows...)); err == nil {
		t.Error("stats of 1001 remailers are accepted")
	}
	long := strings.Repeat("1", 65)
	for _, version := range []string{"4:\r0", "4:\x1b[2J", long} {
		k := pi.alpha
		k.version = version
		if err := CheckPubring(testPubring(k)); err == nil {
			t.Errorf("a key with the version %q is accepted", version)
		}
	}
	// Names go into the pin file and into replies to remailer-conf.
	for name, ok := range map[string]bool{long[1:]: true, long: false, "\x1b[2J": false} {
		k := pi.alpha
		k.name = name
		if err := CheckPubring(testPubring(k)); (err == nil) != ok {
			t.Errorf("a key with the name %q: %v, want accepted %v", name, err, ok)
		}
		_, rows, err := readStats(bytes.NewReader(testStats(time.Hour, name+" 10 100")), "test", func(string, ...any) {})
		if err != nil || (len(rows) == 1) != ok {
			t.Errorf("stats for the name %q: %v %v, want accepted %v", name, rows, err, ok)
		}
	}
}

// TestKeyringWarnings checks that what a pinger wrote is reported without its
// control characters, and not at length.
func TestKeyringWarnings(t *testing.T) {
	pi := newPinImport(t)
	bad := pi.alpha
	bad.from, bad.to = "2020-01-01", "2020-01-15"
	var said []string
	note := func(format string, a ...any) { said = append(said, fmt.Sprintf(format, a...)) }
	ring := strings.Replace(string(testPubring(bad)), bad.keyid(), "\x1b[2J"+strings.Repeat("x", 1000), 1) +
		strings.Repeat("n", 1000) + "\x1b[2J a@example.org 00 4 E 2020-01-01 2020-01-15\n"
	if _, err := readPubring(strings.NewReader(ring), time.Now(), false, note); err != nil {
		t.Fatal(err)
	}
	readStats(bytes.NewReader(testStats(time.Hour, "\x1b[2J"+strings.Repeat("s", 1000)+" 10 100")), "test", note)
	if len(said) != 3 {
		t.Errorf("%d warnings, want one per entry: %q", len(said), said)
	}
	for _, s := range said {
		if strings.Contains(s, "\x1b") || len(s) > 200 {
			t.Errorf("reported as %q", s)
		}
	}
}

// TestPinLimit checks that a pinger can't fill the pin file with made-up
// remailers or key changes, and that this doesn't push out the pins of real
// ones.
func TestPinLimit(t *testing.T) {
	pi := newPinImport(t)
	pi.load(pi.alpha)
	for i := range 6 {
		pi.load(append(madeUp(fmt.Sprintf("r%dx", i), 999, pi.alpha.from, pi.alpha.to), pi.alpha)...)
	}
	for i := range 6 {
		changed := madeUp("r0x", 999, pi.alpha.from, pi.alpha.to)
		for j := range changed {
			changed[j].seed += byte(i + 1)
		}
		pi.load(append(changed, pi.alpha)...)
	}
	s, err := LoadPins(pi.pinFile)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(s.Pins); n > 5000 {
		t.Errorf("%d remailers are pinned", n)
	}
	if n := len(s.Held); n > 5000 || n < 999 {
		t.Errorf("%d changes are held", n)
	}
	if got := pi.load(pi.forged); got != "" {
		t.Errorf("an unexpected key is used: %s", got)
	}
}

// TestHeadersValid checks that the list of remailers in a remailer-conf
// reply has only keys, not any line of seven words in the pinger's file.
func TestHeadersValid(t *testing.T) {
	pi := newPinImport(t)
	file := filepath.Join(t.TempDir(), "pubring.mix")
	content := append([]byte("Buy pills at our new shop today\n\n"), testPubring(pi.alpha, pi.beta)...)
	if err := os.WriteFile(file, content, 0644); err != nil {
		t.Fatal(err)
	}
	headers, err := Headers(file)
	if err != nil || len(headers) != 2 {
		t.Errorf("headers %q, error %v; want those of alpha and beta", headers, err)
	}
}
