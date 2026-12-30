package main

import (
	"bytes"
	"net/mail"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
	_ "time/tzdata" // TZ=Asia/Kolkata works without system time zone files
)

func TestMessageIDDomain(t *testing.T) {
	setupTestConfig(t)
	cfg.Remailer.Address = "mix@remailer.invalid"
	for _, tt := range []struct{ messageDomain, want string }{
		{"", "remailer.invalid"}, // default: remailer.address
		{"mail.example.invalid", "mail.example.invalid"},
		{"bad domain", "remailer.invalid"},     // invalid: ignored
		{"x>\r\nBcc: a@b", "remailer.invalid"}, // header-breaking: ignored
		{"a@b", "remailer.invalid"},
	} {
		cfg.Mail.MessageDomain = tt.messageDomain
		id := messageID()
		if !strings.HasPrefix(id, "<") || !strings.HasSuffix(id, "@"+tt.want+">") {
			t.Errorf("message_domain %q: got %q, want a Message-ID ending in @%s>", tt.messageDomain, id, tt.want)
		}
	}
}

func TestNagInvalidMessageDomain(t *testing.T) {
	setupTestConfig(t)
	logged := captureLog(t)
	cfg.Mail.MessageDomain = "good.example.invalid"
	nagOperator()
	if strings.Contains(logged.String(), "message_domain") {
		t.Errorf("A valid message_domain shouldn't be reported, got:\n%s", logged)
	}
	cfg.Mail.MessageDomain = "not valid"
	nagOperator()
	if !strings.Contains(logged.String(), "message_domain") {
		t.Errorf("An invalid message_domain should be reported, got:\n%s", logged)
	}
}

// TestNagPacketAge checks the warnings about a remailer.max_age that refuses
// fresh packets, and about a remailer.key_grace from an older example.
func TestNagPacketAge(t *testing.T) {
	setupTestConfig(t)
	logged := captureLog(t)
	nagOperator()
	if s := logged.String(); strings.Contains(s, "max_age") || strings.Contains(s, "key_grace") {
		t.Errorf("the defaults give a warning:\n%s", s)
	}
	cfg.Remailer.MaxAge, cfg.Remailer.Keygrace = 2, 15
	nagOperator()
	if s := logged.String(); !strings.Contains(s, "max_age is 2") || !strings.Contains(s, "key_grace is 15") {
		t.Errorf("no warning:\n%s", s)
	}
}

// TestMailDatesUTC checks that the Date and Message-ID an exit sets don't
// show the remailer's time zone.
func TestMailDatesUTC(t *testing.T) {
	if !inTimeZone(t, "Asia/Kolkata") {
		return
	}
	setupTestConfig(t)
	cfg.Mail.MXRelay = false
	cfg.Mail.SMTPRelay = "localhost"
	cfg.Files.Pooldir = t.TempDir()
	server := newFakeSMTP(t, nil, false, "")
	file := writePoolMessage(t, "To: alice@example.invalid\n")
	if _, err := mailPoolFile(file); err != nil {
		t.Fatalf("mailPoolFile failed: %s", err)
	}
	server.mu.Lock()
	data := server.data
	server.mu.Unlock()
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if date := msg.Header.Get("Date"); !strings.HasSuffix(date, " +0000") {
		t.Errorf("Date %q should be UTC", date)
	}
	id := strings.TrimPrefix(msg.Header.Get("Message-Id"), "<")
	stamp, err := time.Parse("20060102.150405", id[:min(len(id), 15)])
	if err != nil || time.Since(stamp).Abs() > time.Minute {
		t.Errorf("Message-ID %q should start with the UTC time", id)
	}
}

// inTimeZone runs the calling test again in a child process with TZ set to
// tz, and reports whether it is that child.  Setting time.Local in the test
// itself races with every timer still running in the process, since each
// one reads it when it fires.
func inTimeZone(t *testing.T, tz string) bool {
	t.Helper()
	if os.Getenv("YAMN_TEST_TZ") == tz {
		if _, offset := time.Now().Zone(); offset == 0 {
			t.Fatalf("TZ=%s gives UTC", tz)
		}
		return true
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
	cmd.Env = append(os.Environ(), "TZ="+tz, "YAMN_TEST_TZ="+tz)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("with TZ=%s: %v\n%s", tz, err, out)
	}
	return false
}
