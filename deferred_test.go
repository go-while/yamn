package main

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/crooks/yamn/idlog"
)

// setupDeferredTest gives the test a pool that sends every message in a
// batch, and a mail server that defers a@example.invalid.
func setupDeferredTest(t *testing.T) *fakeSMTP {
	t.Helper()
	server := setupDeliveryTest(t)
	server.mu.Lock()
	server.rcptReply = map[string]string{"a@example.invalid": "451 4.7.1 try later"}
	server.mu.Unlock()
	cfg.Pool.Size, cfg.Pool.MinSend, cfg.Pool.Rate = 0, 1, 100
	return server
}

// rcptCount returns how many recipients the server has been given so far.
func rcptCount(s *fakeSMTP) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.rcpts)
}

// TestDeferredMailLeavesMix checks that messages whose delivery failed for
// now don't count as messages to mix with: a new one mustn't leave almost
// alone because its pool also holds twenty that somebody made undeliverable.
func TestDeferredMailLeavesMix(t *testing.T) {
	server := setupDeferredTest(t)
	for range 20 {
		if _, err := writePlainToPool([]byte("To: a@example.invalid\n\nbody\n"), "m"); err != nil {
			t.Fatal(err)
		}
	}
	sendPoolBatch()
	tried := rcptCount(server)
	if tried != 20 {
		t.Fatalf("the first batch tried %d messages, want 20", tried)
	}
	// A normal remailer now gets a single new message.
	cfg.Pool.Size, cfg.Pool.MinSend, cfg.Pool.Rate = 5, 5, 65
	file := writePoolMessage(t, "To: b@example.invalid\n")
	for range 3 {
		sendPoolBatch()
	}
	if _, err := os.Stat(file); err != nil {
		t.Error("the only new message was sent without others to mix with")
	}
	if n := rcptCount(server); n != tried {
		t.Errorf("%d more deliveries were tried before their retry was due", n-tried)
	}
}

// TestDeferredMailRetries checks when a deferred message is tried again:
// after 15 minutes, after 30 and then every hour, also in a pool too small
// for a batch, and only for the recipients that aren't done.
func TestDeferredMailRetries(t *testing.T) {
	server := setupDeferredTest(t)
	writePoolMessage(t, "To: a@example.invalid, b@example.invalid\n")
	sendPoolBatch()
	cfg.Pool.Size, cfg.Pool.MinSend = 5, 5
	deferred := func() string {
		t.Helper()
		files, err := os.ReadDir(cfg.Files.Pooldir)
		if err != nil {
			t.Fatal(err)
		}
		for _, f := range files {
			if !strings.HasPrefix(f.Name(), ".") {
				return filepath.Join(cfg.Files.Pooldir, f.Name())
			}
		}
		t.Fatal("the message left the pool")
		return ""
	}
	tries := rcptCount(server)
	for i, wait := range []time.Duration{15, 30, 60, 60, 60} {
		for _, tt := range []struct {
			passed time.Duration
			want   int
		}{{wait*time.Minute - time.Minute, tries}, {wait*time.Minute + time.Second, tries + 1}} {
			failed := time.Now().Add(-tt.passed)
			if err := os.Chtimes(deferred(), failed, failed); err != nil {
				t.Fatal(err)
			}
			sendPoolBatch()
			if got := rcptCount(server); got != tt.want {
				t.Fatalf("%s after failure %d: %d recipients tried, want %d", tt.passed, i+1, got, tt.want)
			}
		}
		tries++
	}
	// The server accepts it at last.
	server.mu.Lock()
	server.rcptReply = nil
	server.sessions = nil
	server.mu.Unlock()
	failed := time.Now().Add(-61 * time.Minute)
	if err := os.Chtimes(deferred(), failed, failed); err != nil {
		t.Fatal(err)
	}
	sendPoolBatch()
	server.mu.Lock()
	defer server.mu.Unlock()
	if want := [][]string{{"a@example.invalid"}}; !slices.EqualFunc(server.sessions, want, slices.Equal) {
		t.Errorf("the last try went to %q, want %q", server.sessions, want)
	}
	for _, prefix := range []string{"m", "d"} {
		if n := len(poolFiles(t, cfg.Files.Pooldir, prefix)); n != 0 {
			t.Errorf("%d %s files left after the delivery", n, prefix)
		}
	}
}

// TestDeferredMailFlush checks that a client's -S tries a message again at
// once, whatever failed before.
func TestDeferredMailFlush(t *testing.T) {
	server := setupDeferredTest(t)
	writePoolMessage(t, "To: a@example.invalid\n")
	poolOutboundSend()
	if n := len(poolFiles(t, cfg.Files.Pooldir, "d")); n != 1 {
		t.Fatalf("%d messages wait for another try after the first flush, want 1", n)
	}
	server.mu.Lock()
	server.rcptReply = nil
	server.mu.Unlock()
	poolOutboundSend()
	if _, _, delivered := server.result(); !delivered {
		t.Error("the second flush didn't send the message")
	}
}

// TestRetryOrder checks that the message that has been due the longest comes
// first: when there are more than one round can try, new ones would leave out
// the others.  After nine failures the next try comes after four hours.
func TestRetryOrder(t *testing.T) {
	setupDeferredTest(t)
	for name, minutes := range map[string]int{"d9-a": 300, "d9s-b": 420, "d9-c": 360, "d9-d": 180, "d8-g": 150, "d1-e": 60, "d2-f": 300} {
		file := filepath.Join(cfg.Files.Pooldir, name)
		if err := os.WriteFile(file, []byte("x"), 0600); err != nil {
			t.Fatal(err)
		}
		at := time.Now().Add(time.Duration(-minutes) * time.Minute)
		if err := os.Chtimes(file, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := dueRetries(), []string{"d2-f", "d9s-b", "d9-c", "d8-g", "d9-a", "d1-e"}; !slices.Equal(got, want) {
		t.Errorf("order %q, want %q", got, want)
	}
}

// TestSlowServersApart checks that messages to servers that never answer don't
// keep the others from their retries, however many they are, and that a message
// belongs to them for good after one such try.
func TestSlowServersApart(t *testing.T) {
	server := setupMXDelivery(t, nil)
	oldTimeout, oldFirst, oldSlow := smtpTimeout, firstTimeout, slowTry
	smtpTimeout, firstTimeout, slowTry = 2*time.Second, 200*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { smtpTimeout, firstTimeout, slowTry = oldTimeout, oldFirst, oldSlow })
	dialGood := smtpDial
	smtpDial = func(network, address string) (net.Conn, error) {
		if !strings.Contains(address, "silent") {
			return dialGood(network, address)
		}
		c, s := net.Pipe()
		t.Cleanup(func() { s.Close() })
		return c, nil
	}
	send := func(name, to string) string {
		t.Helper()
		file := filepath.Join(cfg.Files.Pooldir, name)
		if err := os.WriteFile(file, []byte("To: a@"+to+"\n\nbody\n"), 0600); err != nil {
			t.Fatal(err)
		}
		due := time.Now().Add(-5 * time.Hour)
		if err := os.Chtimes(file, due, due); err != nil {
			t.Fatal(err)
		}
		return name
	}
	sendPoolFiles([]string{send("mfirst", "silent.invalid"), send("d2-again", "silent.invalid")}, 0)
	server.mu.Lock()
	server.rcptReply = map[string]string{"a@later.invalid": "451 4.7.1 try later"}
	server.mu.Unlock()
	sendPoolFiles([]string{send("d3s-stays", "later.invalid"), send("d3-answered", "later.invalid")}, 0)
	if got, want := poolFilesNames(t, cfg.Files.Pooldir, "d"), []string{"d1s-first", "d3s-again", "d4-answered", "d4s-stays"}; !slices.Equal(got, want) {
		t.Errorf("the pool has %q, want %q", got, want)
	}
	for i := range 2 * poolWorkers() {
		send(fmt.Sprintf("d1s-%d", i), "silent.invalid")
	}
	send("d2-good", "good.invalid")
	start := time.Now()
	round := make(chan struct{})
	go func() {
		sendUnmixed()
		close(round)
	}()
	for {
		if _, _, delivered := server.result(); delivered {
			break
		}
		if time.Since(start) > smtpTimeout/2 {
			t.Error("a message waits for those to servers that never answer")
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	<-round
}

// TestSingleRunSendsWithoutDatabases checks that a single remailer run has
// released the databases before it sends: a slow mail server would keep the
// next run, from cron, from reading mail.
func TestSingleRunSendsWithoutDatabases(t *testing.T) {
	setupSingleRun(t)
	cfg.Files.IDlog = filepath.Join(t.TempDir(), "idlog")
	dialed := false
	smtpDial = func(string, string) (net.Conn, error) {
		dialed = true
		db, err := idlog.NewIDLog(cfg.Files.IDlog, 16)
		if err != nil {
			t.Errorf("the ID log is still in use while sending: %s", err)
		} else {
			db.Close()
		}
		return nil, errors.New("no mail server")
	}
	if err := loopServer(); err != nil {
		t.Fatalf("loopServer: %s", err)
	}
	if !dialed {
		t.Error("the run sent nothing")
	}
}

// TestRetryLimit checks that messages to servers that never answer can't fill
// the disk, and that those go first, not the ones that wait the longest.
func TestRetryLimit(t *testing.T) {
	setupDeferredTest(t)
	// 9 messages of 200 MB, as sparse files.
	for _, name := range []string{"d9-a", "d8-b", "d7-c", "d1s-e", "d1s-f", "d1s-g", "d1s-h", "d1s-i", "d1s-j"} {
		name = filepath.Join(cfg.Files.Pooldir, name)
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(name, 200<<20); err != nil {
			t.Fatal(err)
		}
	}
	dueRetries()
	if fast, slow := bySpeed(poolFilesNames(t, cfg.Files.Pooldir, "d")); len(fast) != 3 || len(slow) != 2 {
		t.Errorf("kept %q and %q, want all three that were answered and two others", fast, slow)
	}
	// One that couldn't be deleted doesn't count: another would go for it.
	send := func(name string) {
		t.Helper()
		name = filepath.Join(cfg.Files.Pooldir, name)
		if err := os.WriteFile(name, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(name, 200<<20); err != nil {
			t.Fatal(err)
		}
	}
	send("d1-finished")
	unsaved.set("d1-finished", unsavedNote{finished: true})
	dueRetries()
	if left := poolFilesNames(t, cfg.Files.Pooldir, "d"); len(left) != 5 || slices.Contains(left, "d1-finished") {
		t.Errorf("%q left, want the five from before", left)
	}
}

// TestSendPanic checks that a message which makes the sending code panic is
// dropped: the daemon would end with every start again.
func TestSendPanic(t *testing.T) {
	setupMXDelivery(t, nil)
	smtpDial = func(string, string) (net.Conn, error) { panic("a bug") }
	sendPoolFiles([]string{filepath.Base(writePoolMessage(t, "To: a@example.invalid\n"))}, 0)
	if left := poolFilesNames(t, cfg.Files.Pooldir, ""); len(left) > 0 {
		t.Errorf("%q left in the pool", left)
	}
}
