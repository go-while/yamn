package main

import (
	"bytes"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const identifyingMessage = "From: John Smith <john@real.invalid>\n" +
	"Reply-To: john@real.invalid\n" +
	"To: \"Alice, from the club\" <alice@example.invalid>\n" +
	"Bcc: bob@example.invalid\n" +
	"Subject: hello\n" +
	"Date: Tue, 20 Oct 2026 14:00:00 +0200\n" +
	"Message-ID: <123@johns-laptop.local>\n" +
	"User-Agent: Leaky/1.0\n" +
	"X-Mailer: Leaky\n" +
	"In-Reply-To: <your-copy@list.invalid>\n" +
	"References: <1@johns-laptop.real.invalid> <your-copy@list.invalid>\n" +
	"Content-Type: text/plain\n" +
	"Content-Language: de-DE\n" +
	"MIME-Version: 1.0 (Mac OS X Mail 16.0 \\(3826.1\\))\n" +
	"\nThe body.\n"

func TestStripClientHeaders(t *testing.T) {
	setupTestConfig(t)
	msg, err := mail.ReadMessage(strings.NewReader(identifyingMessage))
	if err != nil {
		t.Fatal(err)
	}
	removed := stripClientHeaders(msg.Header)
	wantRemoved := []string{"Content-Language", "Date", "From", "In-Reply-To", "Message-Id", "References", "Reply-To", "User-Agent", "X-Mailer",
		"comment in Mime-Version", "names in To"}
	if !slices.Equal(removed, wantRemoved) {
		t.Errorf("Removed: got %q, want %q", removed, wantRemoved)
	}
	var kept []string
	for k := range msg.Header {
		kept = append(kept, k)
	}
	slices.Sort(kept)
	wantKept := []string{"Bcc", "Content-Type", "Mime-Version", "Subject", "To"}
	if !slices.Equal(kept, wantKept) {
		t.Errorf("Kept: got %q, want %q", kept, wantKept)
	}
}

// TestStripClientHeadersUnusable checks that names don't stay in a header that
// has no address to send to.
func TestStripClientHeadersUnusable(t *testing.T) {
	setupTestConfig(t)
	const no = " (no usable address)"
	for _, tt := range []struct {
		h, value, want string
		removed        []string
	}{
		{"To", "My committee:;", noRecipients, []string{"To" + no}},
		{"To", "Smith, John <a@example.invalid>", noRecipients, []string{"To" + no}},
		{"Cc", "John Smith a@example.invalid", "", []string{"Cc" + no}},
		{"Bcc", "John Smith <a@[192.0.2.1]>", "", []string{"Bcc" + no}},
		{"To", "Undisclosed-Recipients:;", "Undisclosed-Recipients:;", nil},
		{"Cc", "", "", nil},
	} {
		h := mail.Header{tt.h: {tt.value}, "Subject": {"x"}}
		if removed := stripClientHeaders(h); !slices.Equal(removed, tt.removed) || h.Get(tt.h) != tt.want {
			t.Errorf("%s: %s became %q, removed %q, want %q and %q", tt.h, tt.value, h.Get(tt.h), removed, tt.want, tt.removed)
		}
	}
}

// TestStripClientHeadersKeepFrom checks that --keep-from and --keep-reply-to
// each keep their header unchanged, and nothing else.
func TestStripClientHeadersKeepFrom(t *testing.T) {
	setupTestConfig(t)
	for _, tc := range []struct {
		keep          []string
		from, replyTo string
	}{
		{[]string{"From"}, "John Smith <john@real.invalid>", ""},
		{[]string{"Reply-To"}, "", "john@real.invalid"},
		{[]string{"From", "Reply-To"}, "John Smith <john@real.invalid>", "john@real.invalid"},
	} {
		msg, err := mail.ReadMessage(strings.NewReader(identifyingMessage))
		if err != nil {
			t.Fatal(err)
		}
		removed := stripClientHeaders(msg.Header, tc.keep...)
		if got := msg.Header.Get("From"); got != tc.from {
			t.Errorf("keep %q: From got %q, want %q", tc.keep, got, tc.from)
		}
		if got := msg.Header.Get("Reply-To"); got != tc.replyTo {
			t.Errorf("keep %q: Reply-To got %q, want %q", tc.keep, got, tc.replyTo)
		}
		if !slices.Contains(removed, "User-Agent") {
			t.Errorf("User-Agent should still be removed, removed %q", removed)
		}
	}
}

// sendThroughExit runs the real client on a message and decodes the result
// at the exit.  It returns the plaintext the exit pools for delivery and the
// notices the client printed.
// setFlags, if not nil, sets the --keep-* flags.
func sendThroughExit(t *testing.T, message string, setFlags func()) (delivered []byte, notices string) {
	t.Helper()
	_, exit := setupRoundTrip(t)
	cfg.Urls.Fetch = false
	flag.Chain = exit.address
	flag.Copies = 1
	if setFlags != nil {
		setFlags()
	}
	out := new(bytes.Buffer)
	oldOutput := clientOutput
	clientOutput = out
	t.Cleanup(func() { clientOutput = oldOutput })

	msgFile := filepath.Join(t.TempDir(), "message.txt")
	if err := os.WriteFile(msgFile, []byte(message), 0600); err != nil {
		t.Fatal(err)
	}
	flag.Args = []string{msgFile}
	clientPool := t.TempDir()
	cfg.Files.Pooldir = clientPool
	mixprep()
	exitPool := deliverPool(t, clientPool, exit, true)
	files := poolFiles(t, exitPool, "m")
	if len(files) != 1 {
		t.Fatalf("Exit should pool 1 message, got %d", len(files))
	}
	return files[0], out.String()
}

// TestWarnExit checks the warnings about messages that most exits drop.
func TestWarnExit(t *testing.T) {
	setupTestConfig(t)
	out := new(bytes.Buffer)
	oldOutput := clientOutput
	clientOutput = out
	t.Cleanup(func() { clientOutput = oldOutput })
	eleven := "a@example.invalid"
	for i := range 10 {
		eleven += fmt.Sprintf(", b%d@example.invalid", i)
	}
	for _, tt := range []struct{ header, exit, want string }{
		{"Newsgroups: misc.test", "*", "news"},
		{"Newsgroups: misc.test", "exit", ""},
		{"Newsgroups: misc.test\nTo: gate@example.invalid", "*", ""},
		{"To: a@example.invalid\nCc: a@example.invalid", "*", ""},
		{"Bcc: " + eleven, "exit", "11 recipients"},
	} {
		out.Reset()
		warnExit([]byte(tt.header+"\n\nbody\n"), tt.exit)
		if got := out.String(); !strings.Contains(got, tt.want) || (got == "") != (tt.want == "") {
			t.Errorf("%s through %s: %q, want %q", tt.header, tt.exit, got, tt.want)
		}
	}
}

func TestMixprepStripsHeaders(t *testing.T) {
	delivered, notices := sendThroughExit(t, identifyingMessage, nil)
	// The exit's pool file starts with its own Yamn-Pooled-Date header,
	// followed by the client's message.
	msg, err := mail.ReadMessage(bytes.NewReader(delivered))
	if err != nil {
		t.Fatalf("Delivered message doesn't parse: %s", err)
	}
	for _, h := range []string{"User-Agent", "X-Mailer", "Date", "Message-Id", "From", "Reply-To", "In-Reply-To", "References", "Content-Language"} {
		if v := msg.Header.Get(h); v != "" {
			t.Errorf("%s should have been removed by the client, got %q", h, v)
		}
	}
	if bytes.Contains(delivered, []byte("real.invalid")) || bytes.Contains(delivered, []byte("John Smith")) {
		t.Errorf("The sender's name or address reached the exit:\n%s", delivered)
	}
	for h, want := range map[string]string{
		"To":           "alice@example.invalid",
		"Bcc":          "bob@example.invalid",
		"Subject":      "hello",
		"Mime-Version": "1.0",
	} {
		if got := msg.Header.Get(h); got != want {
			t.Errorf("%s: got %q, want %q", h, got, want)
		}
	}
	if !bytes.Contains(delivered, []byte("The body.")) {
		t.Error("Body missing from the message the exit received")
	}
	for _, want := range []string{"From", "Reply-To", "User-Agent", "--keep-headers", "--keep-from", "--keep-reply-to", "--keep-references"} {
		if !strings.Contains(notices, want) {
			t.Errorf("The client's notice should mention %q, got %q", want, notices)
		}
	}
}

// TestMixprepKeepFrom sends a pseudonym From with --keep-from: the exit
// receives it unchanged, while Reply-To and the other headers are removed.
func TestMixprepKeepFrom(t *testing.T) {
	delivered, notices := sendThroughExit(t, identifyingMessage, func() { flag.KeepFrom = true })
	msg, err := mail.ReadMessage(bytes.NewReader(delivered))
	if err != nil {
		t.Fatalf("Delivered message doesn't parse: %s", err)
	}
	if got := msg.Header.Get("From"); got != "John Smith <john@real.invalid>" {
		t.Errorf("From: got %q, want it unchanged", got)
	}
	for _, h := range []string{"Reply-To", "User-Agent"} {
		if v := msg.Header.Get(h); v != "" {
			t.Errorf("%s should have been removed, got %q", h, v)
		}
	}
	if strings.Contains(notices, "From,") || !strings.Contains(notices, "Reply-To") {
		t.Errorf("Notice should list Reply-To but not From, got %q", notices)
	}
}

func TestMixprepKeepHeaders(t *testing.T) {
	delivered, notices := sendThroughExit(t, identifyingMessage, func() { flag.KeepHeaders = true })
	for _, h := range []string{"User-Agent: Leaky/1.0", "John Smith", "Reply-To: john@real.invalid"} {
		if !bytes.Contains(delivered, []byte(h)) {
			t.Errorf("%q should be kept with --keep-headers", h)
		}
	}
	if notices != "" {
		t.Errorf("Nothing removed, so nothing to report; got %q", notices)
	}
}

// TestReadMessageStdin checks that a message from stdin gets the same
// treatment as one from a file: --to, --subject and header stripping.
func TestReadMessageStdin(t *testing.T) {
	setupTestConfig(t)
	flag.To = "carol@example.invalid"
	flag.Subject = "from flags"
	oldOutput := clientOutput
	clientOutput = new(bytes.Buffer)
	t.Cleanup(func() { clientOutput = oldOutput })
	plain := readMessage(strings.NewReader("To: alice@example.invalid\nUser-Agent: Leaky\n\nbody\n"), "stdin")
	msg, err := mail.ReadMessage(bytes.NewReader(plain))
	if err != nil {
		t.Fatal(err)
	}
	if msg.Header.Get("To") != "carol@example.invalid" || msg.Header.Get("Subject") != "from flags" {
		t.Errorf("--to/--subject not applied: To=%q Subject=%q", msg.Header.Get("To"), msg.Header.Get("Subject"))
	}
	if msg.Header.Get("User-Agent") != "" {
		t.Error("User-Agent should be removed from stdin messages too")
	}
}

// TestReadMessageGivenRecipient checks that a message with a recipient on the
// command line only goes there, not to the Cc and Bcc addresses in it, and
// keeps the Newsgroups header a mail2news gateway needs.
func TestReadMessageGivenRecipient(t *testing.T) {
	setupTestConfig(t)
	flag.To = "carol@example.invalid"
	notices := new(bytes.Buffer)
	oldOutput := clientOutput
	clientOutput = notices
	t.Cleanup(func() { clientOutput = oldOutput })
	const message = "To: alice@example.invalid\nCc: bob@example.invalid\n" +
		"Bcc: me@real.invalid\nNewsgroups: alt.test\n\nbody\n"
	for keep, want := range map[bool]string{false: "", true: "bob@example.invalid me@real.invalid"} {
		flag.KeepHeaders = keep
		notices.Reset()
		msg, err := mail.ReadMessage(bytes.NewReader(readMessage(strings.NewReader(message), "stdin")))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.TrimSpace(msg.Header.Get("Cc") + " " + msg.Header.Get("Bcc")); got != want {
			t.Errorf("keep-headers=%v: Cc and Bcc are %q, want %q", keep, got, want)
		}
		if to, ng := msg.Header.Get("To"), msg.Header.Get("Newsgroups"); to != "carol@example.invalid" || ng != "alt.test" {
			t.Errorf("keep-headers=%v: To %q, Newsgroups %q", keep, to, ng)
		}
		if told := strings.Contains(notices.String(), "Cc, Bcc. To send to them too, name all recipients in the message"); told == keep {
			t.Errorf("keep-headers=%v: notices %q", keep, notices)
		}
	}
}

// TestReadMessageSpacedNames checks that the client reads headers with a space
// before the colon like any other mail program.
func TestReadMessageSpacedNames(t *testing.T) {
	setupTestConfig(t)
	oldOutput := clientOutput
	clientOutput = new(bytes.Buffer)
	t.Cleanup(func() { clientOutput = oldOutput })
	const message = "To : alice@example.invalid\nto: bob@example.invalid\nBCC\t: carol@example.invalid\n" +
		"X-Mailer : Leaky\nNewsgroups: alt.test\n\nbody\n"
	msg, err := mail.ReadMessage(bytes.NewReader(readMessage(strings.NewReader(message), "stdin")))
	if err != nil {
		t.Fatal(err)
	}
	to := headToAddy(msg.Header, "To")
	slices.Sort(to)
	if want := []string{"alice@example.invalid", "bob@example.invalid"}; !slices.Equal(to, want) {
		t.Errorf("To has %q, want %q", to, want)
	}
	if bcc := msg.Header.Get("Bcc"); bcc != "carol@example.invalid" || len(msg.Header) != 3 {
		t.Errorf("headers sent: %q, want To, Bcc and Newsgroups", msg.Header)
	}
}

// TestMixprepStdinStripsHeaders runs the client with the message on stdin.
func TestMixprepStdinStripsHeaders(t *testing.T) {
	_, exit := setupRoundTrip(t)
	cfg.Urls.Fetch = false
	flag.Chain = exit.address
	flag.Copies = 1
	flag.Args = nil
	oldOutput := clientOutput
	clientOutput = new(bytes.Buffer)
	t.Cleanup(func() { clientOutput = oldOutput })
	stdinFile := filepath.Join(t.TempDir(), "stdin.txt")
	if err := os.WriteFile(stdinFile, []byte(identifyingMessage), 0600); err != nil {
		t.Fatal(err)
	}
	stdin, err := os.Open(stdinFile)
	if err != nil {
		t.Fatal(err)
	}
	defer stdin.Close()
	oldStdin := os.Stdin
	os.Stdin = stdin
	t.Cleanup(func() { os.Stdin = oldStdin })

	clientPool := t.TempDir()
	cfg.Files.Pooldir = clientPool
	mixprep()
	files := poolFiles(t, deliverPool(t, clientPool, exit, true), "m")
	if len(files) != 1 || bytes.Contains(files[0], []byte("User-Agent")) {
		t.Fatalf("Expected 1 delivered message without User-Agent, got %d messages", len(files))
	}
}

// TestClientKeepsReferences checks when the IDs of the answered mail are
// sent: in news, where they are public, and with --keep-references.
func TestClientKeepsReferences(t *testing.T) {
	const reply = "To: gateway@example.invalid\nSubject: Re: x\nReferences: <1@a> <2@b>\nIn-Reply-To: <2@b>\n"
	for _, tc := range []struct {
		message string
		keep    bool
		want    string
	}{
		{reply, false, ""},
		{reply, true, "<1@a> <2@b><2@b>"},
		{reply + "Newsgroups: alt.test\nX-Mailer: x\n", false, "<1@a> <2@b><2@b>"},
	} {
		setupTestConfig(t)
		flag.KeepReferences = tc.keep
		notices := new(bytes.Buffer)
		oldOutput := clientOutput
		clientOutput = notices
		msg, err := mail.ReadMessage(bytes.NewReader(readMessage(strings.NewReader(tc.message+"\nbody\n"), "stdin")))
		clientOutput = oldOutput
		if err != nil {
			t.Fatal(err)
		}
		if got := msg.Header.Get("References") + msg.Header.Get("In-Reply-To"); got != tc.want {
			t.Errorf("keep %v: %q is sent for %q, want %q", tc.keep, got, tc.message, tc.want)
		}
		if told := strings.Contains(notices.String(), "--keep-references"); told != (tc.want == "") {
			t.Errorf("keep %v: notice %q", tc.keep, notices)
		}
	}
}
