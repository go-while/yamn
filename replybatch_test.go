package main

import (
	"testing"
	"time"
)

// TestPoolBatchRepliesCapped checks that a pool batch sends at most
// maxRepliesPerBatch remailer-* replies, so replies to mail servers that
// never answer hold up a batch for one SMTP timeout, not one per reply.
func TestPoolBatchRepliesCapped(t *testing.T) {
	setupTarpitTest(t, time.Second)
	newFakeSMTP(t, nil, false, "greeting")
	for i := 0; i < 5; i++ {
		if err := writeReplyToPool([]byte("To: victim@tarpit.example\n\nHelp\n")); err != nil {
			t.Fatal(err)
		}
	}
	sendPoolBatch()
	left, _ := readDir(cfg.Files.Pooldir, "r")
	if len(left) != 3 {
		t.Errorf("%d replies left in the pool after one batch, want 3 (2 sent)", len(left))
	}
}
