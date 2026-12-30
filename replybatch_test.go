package main

import (
	"context"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestPoolBatchRepliesCapped checks that a pool batch sends at most
// maxRepliesPerBatch remailer-* replies, so replies to mail servers that
// never answer hold up a batch for one SMTP timeout, not one per reply.
func TestPoolBatchRepliesCapped(t *testing.T) {
	setupTarpitTest(t, time.Second)
	// Every connection goes to a server that never says a word.
	var dials atomic.Int32
	oldDial := smtpDial
	smtpDial = func(string, string) (net.Conn, error) {
		dials.Add(1)
		c, s := net.Pipe()
		t.Cleanup(func() { s.Close() })
		return c, nil
	}
	t.Cleanup(func() { smtpDial = oldDial })
	for i := 0; i < 11; i++ {
		if err := writeReplyToPool([]byte("To: victim@tarpit.example\n\nHelp\n"), false); err != nil {
			t.Fatal(err)
		}
	}
	sendPoolBatch()
	names, _ := readDir(cfg.Files.Pooldir, "r")
	left := slices.DeleteFunc(names, func(name string) bool { return strings.HasPrefix(name, againMark) })
	if n := dials.Load(); n != 8 || len(left) != 3 {
		t.Errorf("one batch made %d connections and left %d replies untried, want 8 and 3", n, len(left))
	}
}

// TestPingerReplies checks that the replies to pingers are sent, and find room,
// although others wait.
func TestPingerReplies(t *testing.T) {
	server := setupFooReply(t, "")
	oldLimiter := pingerReplies
	pingerReplies = newReplyLimiter(pingerLimits)
	t.Cleanup(func() { pingerReplies = oldLimiter })
	cfg.Remailer.Pingers = []string{"pinger@example.invalid"}
	for range maxPooledReplies {
		if err := writeReplyToPool([]byte("To: x@example.invalid\n\nHelp\n"), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := remailerFoo("remailer-help", "x2@example.invalid"); err == nil {
		t.Error("a reply to anyone with 32 waiting")
	}
	if err := remailerFoo("remailer-help", "pinger+1@example.invalid"); err != nil {
		t.Fatal(err)
	}
	sendUnmixed()
	if got := sentTo(server); !slices.Contains(got, "pinger+1@example.invalid") || len(got) != 1+maxRepliesPerBatch {
		t.Errorf("sent to %q, want the pinger and %d others", got, maxRepliesPerBatch)
	}
	if !fooReplies.allowed("pinger+1@example.invalid") || pingerReplies.allowed("pinger+1@example.invalid") {
		t.Error("counted in the wrong place")
	}
}

// TestReplyBatch checks that replies due for their second try get their turn,
// the oldest first, however many new ones there are.
func TestReplyBatch(t *testing.T) {
	setupTestConfig(t)
	cfg.Files.Pooldir = t.TempDir()
	add := func(name string, age time.Duration) {
		t.Helper()
		file := filepath.Join(cfg.Files.Pooldir, name)
		if err := os.WriteFile(file, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(file, time.Now().Add(-age), time.Now().Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 6 {
		add(fmt.Sprintf("r1-%d", i), time.Hour+time.Duration(i)*time.Minute)
	}
	add("r1-early", time.Minute)
	if got := replyBatch(false); !slices.Equal(got, []string{"r1-5", "r1-4", "r1-3", "r1-2", "r1-1", "r1-0"}) {
		t.Errorf("without new ones: %q", got)
	}
	for i := range 10 {
		add(fmt.Sprintf("r%dnew", i), 0)
	}
	if got := replyBatch(false); len(got) != 8 || !slices.Equal(got[:4], []string{"r1-5", "r1-4", "r1-3", "r1-2"}) || got[4] != "r0new" {
		t.Errorf("with ten new ones: %q", got)
	}
	if got := replyBatch(true); len(got) != 0 {
		t.Errorf("for pingers: %q", got)
	}
}

// TestReplySecondTry checks that a reply which a mail server puts off gets one
// more try a while later, and one that is refused gets none.
func TestReplySecondTry(t *testing.T) {
	for _, tt := range []struct {
		replies []string
		want    int // connections
	}{
		{[]string{"451 4.7.1 greylisted", "250 OK"}, 2},
		{[]string{"451 4.7.1 greylisted", "451 4.7.1 greylisted", "250 OK"}, 2},
		{[]string{"550 5.1.1 no such user", "250 OK"}, 1},
	} {
		server := setupDeliveryTest(t)
		if err := writeReplyToPool([]byte("To: pinger@example.invalid\n\nkey\n"), false); err != nil {
			t.Fatal(err)
		}
		tries := 0
		for _, reply := range tt.replies {
			server.mu.Lock()
			server.rcptReply = map[string]string{"pinger@example.invalid": reply}
			server.mu.Unlock()
			sendUnmixed()
			sendUnmixed() // too early for another try
			waiting := poolFilesNames(t, cfg.Files.Pooldir, "r")
			for _, name := range waiting {
				old := time.Now().Add(-retryWait)
				if err := os.Chtimes(filepath.Join(cfg.Files.Pooldir, name), old, old); err != nil {
					t.Fatal(err)
				}
			}
			server.mu.Lock()
			tries = len(server.dialed)
			server.mu.Unlock()
		}
		_, _, delivered := server.result()
		if left := poolFilesNames(t, cfg.Files.Pooldir, "r"); tries != tt.want || len(left) > 0 || delivered != (tt.replies[tt.want-1] == "250 OK") {
			t.Errorf("%q: %d tries, delivered %t, %q left, want %d tries", tt.replies, tries, delivered, left, tt.want)
		}
	}
}

// TestReplyStop checks that a reply whose try is cut short by a stop stays.
func TestReplyStop(t *testing.T) {
	setupMXDelivery(t, nil)
	oldCtx := stopCtx
	t.Cleanup(func() { stopCtx = oldCtx })
	for _, name := range []string{"r2", "r1-2"} {
		var stop context.CancelFunc
		stopCtx, stop = context.WithCancel(context.Background())
		lookupMX = func(string) ([]*net.MX, error) {
			stop()
			return []*net.MX{{Host: "mx.example.invalid.", Pref: 10}}, nil
		}
		file := filepath.Join(cfg.Files.Pooldir, name)
		if err := os.WriteFile(file, []byte("To: a@example.invalid\n\nkey\n"), 0600); err != nil {
			t.Fatal(err)
		}
		sendReplyFile(name)
		if _, err := os.Stat(file); err != nil {
			t.Errorf("%s: %s", name, err)
		}
	}
}

// TestReplyAgainCapped checks that not more than 32 replies wait for their second
// try, also if several first tries fail at the same time.
func TestReplyAgainCapped(t *testing.T) {
	setupTarpitTest(t, time.Second)
	for range 20 {
		cfg.Files.Pooldir = t.TempDir()
		write := func(name string) {
			if err := os.WriteFile(filepath.Join(cfg.Files.Pooldir, name), []byte("x"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		for i := range maxPooledReplies - 1 {
			write(fmt.Sprintf("r1-w%d", i))
		}
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 40 {
			name := fmt.Sprintf("r%d", i+2)
			write(name)
			wg.Go(func() { <-start; replyAgain(name) })
		}
		close(start)
		wg.Wait()
		if n := len(poolReplies(false, true)); n != maxPooledReplies {
			t.Fatalf("%d replies wait for a second try, want %d", n, maxPooledReplies)
		}
	}
}

// TestReplyPoolCapped checks that no more replies are pooled while 32 wait
// to be sent.
func TestReplyPoolCapped(t *testing.T) {
	setupTarpitTest(t, time.Second)
	for i := 0; i < 32; i++ {
		if err := writeReplyToPool([]byte("To: victim@tarpit.example\n\nHelp\n"), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeReplyToPool([]byte("To: victim@tarpit.example\n\nHelp\n"), false); err == nil {
		t.Error("a 33rd reply was pooled")
	}
	if left, _ := readDir(cfg.Files.Pooldir, "r"); len(left) != 32 {
		t.Errorf("%d replies in the pool, want 32", len(left))
	}
}

// TestReplyPoolCapDoesNotBurnQuota checks that a remailer-* request rejected
// because the reply pool is full does not consume the sender's daily quota
// (Y-F2).
func TestReplyPoolCapDoesNotBurnQuota(t *testing.T) {
	setupTarpitTest(t, time.Second)
	for i := 0; i < maxPooledReplies; i++ {
		if err := writeReplyToPool([]byte("To: victim@tarpit.example\n\nHelp\n"), false); err != nil {
			t.Fatal(err)
		}
	}
	if err := remailerFoo("remailer-help", "alice@example.invalid"); err == nil {
		t.Fatal("remailerFoo should fail when the reply pool is full")
	}
	if !fooReplies.allowed("alice@example.invalid") {
		t.Error("sender quota was consumed even though pooling the reply failed")
	}
}
