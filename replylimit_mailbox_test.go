package main

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// endOfDay is a moment when all of a day's replies are free.
func endOfDay() time.Time { return time.Date(2026, 12, 30, 23, 59, 59, 0, time.UTC) }

// TestReplyLimitOverDay checks that forged requests can't use up the day's
// replies at its start, nor by asking at moments that can be known: a pinger
// that asks later still gets the remailer's key.
func TestReplyLimitOverDay(t *testing.T) {
	for _, tt := range []struct {
		name     string
		step     time.Duration // between two replies that become free
		from     func(i int) string
		asker    string
		perDay   int
		minGiven int // to the asker, who asks at the end of every step
	}{
		{"one mailbox", time.Hour, func(i int) string { return fmt.Sprintf("pinger+x%d@example.invalid", i) }, "pinger+%d@example.invalid", 32, 20},
		{"all", 43 * time.Second, func(i int) string { return fmt.Sprintf("x%d@example.invalid", i) }, "pinger%d@example.invalid", 2048, 1800},
	} {
		l := newReplyLimiter(anyoneLimits)
		now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
		l.now = func() time.Time { return now }
		ask := func(addr string) bool {
			if !l.allowed(addr) {
				return false
			}
			l.record(addr)
			return true
		}
		all, given := 0, 0
		for end := now.Add(24 * time.Hour); now.Before(end); now = now.Add(tt.step) {
			for ask(tt.from(all)) {
				all++
			}
			start := now
			now = now.Add(tt.step - time.Second)
			if now.Before(end) && ask(fmt.Sprintf(tt.asker, given)) {
				given++
			}
			now = start
		}
		if given < tt.minGiven || all+given > tt.perDay {
			t.Errorf("%s: %d forged requests and %d others were answered, want at least %d others and at most %d in all",
				tt.name, all, given, tt.minGiven, tt.perDay)
		}
	}
}

// TestPingerLimit checks that a pinger in remailer.pingers gets the remailer's
// key within the 48 hours before the old one expires, although somebody sends a
// forged request every minute, and that its mail is recognized.
func TestPingerLimit(t *testing.T) {
	setupTestConfig(t)
	cfg.Remailer.Pingers = []string{"Pinger@example.invalid"}
	if !isPinger("pinger+a1@Example.invalid") || isPinger("pinger2@example.invalid") {
		t.Fatal("the wrong mailbox counts as a pinger's")
	}
	pinger, anyone := newReplyLimiter(pingerLimits), newReplyLimiter(anyoneLimits)
	for _, tt := range []struct {
		name     string
		l        *replyLimiter
		min, max int // answers in 48 hours, with a request every two hours
	}{{"in remailer.pingers", pinger, 6, 24}, {"not named", anyone, 0, 5}} {
		now := time.Date(2026, 12, 30, 0, 0, 0, 0, time.UTC)
		tt.l.now = func() time.Time { return now }
		n, answers := 0, 0
		ask := func() bool {
			n++
			addr := fmt.Sprintf("pinger+%d@example.invalid", n)
			if !tt.l.allowed(addr) {
				return false
			}
			tt.l.record(addr)
			return true
		}
		for minute := range 48 * 60 {
			now = now.Add(time.Minute)
			if minute%120 == 60 && ask() {
				answers++
			}
			ask() // a forged one
		}
		if answers < tt.min || answers > tt.max {
			t.Errorf("%s: %d answers with one forged request a minute, want %d to %d", tt.name, answers, tt.min, tt.max)
		}
	}
}

// TestReplyLimitMailbox checks that forged From addresses with different
// +tags get at most 32 replies a day into one inbox, while other
// mailboxes are unaffected.
func TestReplyLimitMailbox(t *testing.T) {
	l := newReplyLimiter(anyoneLimits)
	l.now = endOfDay
	for i := 1; i <= 32; i++ {
		a := fmt.Sprintf("victim+%d@example.invalid", i)
		if !l.allowed(a) {
			t.Fatalf("%s refused after %d replies to the mailbox", a, i-1)
		}
		if err := l.record(a); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []string{"victim+33@example.invalid", "Victim+x@Example.invalid", "victim@example.invalid"} {
		if l.allowed(a) {
			t.Errorf("%s allowed after 32 replies to the mailbox", a)
		}
	}
	for _, a := range []string{"other+1@example.invalid", "victim@other.invalid", "victim-1@example.invalid"} {
		if !l.allowed(a) {
			t.Errorf("%s refused, another mailbox", a)
		}
	}
}

// TestReplyLimitOnionSubdomain checks that .onion subdomains share one
// mailbox cap with their base .onion host.
func TestReplyLimitOnionSubdomain(t *testing.T) {
	onion := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa2.onion"
	other := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb2.onion"
	l := newReplyLimiter(anyoneLimits)
	l.now = endOfDay
	for i := 1; i <= 32; i++ {
		a := fmt.Sprintf("victim@s%d.%s", i, onion)
		if !l.allowed(a) {
			t.Fatalf("%s refused after %d replies", a, i-1)
		}
		if err := l.record(a); err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []string{
		"victim@s33." + onion,
		"victim@a.b." + onion,
		"Victim@S34." + strings.ToUpper(onion),
		"victim+tag@s35." + onion,
		"victim@" + onion,
	} {
		if l.allowed(a) {
			t.Errorf("%s allowed after 32 replies to the .onion mailbox", a)
		}
	}
	for _, a := range []string{"other@s1." + onion, "victim@s1." + other} {
		if !l.allowed(a) {
			t.Errorf("%s refused, another mailbox", a)
		}
	}
}
