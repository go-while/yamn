package main

import (
	"fmt"
	"testing"
)

// TestReplyLimitMailbox checks that forged From addresses with different
// +tags get at most maxPerMailbox replies a day into one inbox, while other
// mailboxes are unaffected.
func TestReplyLimitMailbox(t *testing.T) {
	l := newReplyLimiter()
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
