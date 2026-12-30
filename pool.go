// vim: tabstop=2 shiftwidth=2

package main

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/mail"
	"os"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	//"github.com/codahale/blake2"
	"github.com/Masterminds/log-go"
	"github.com/crooks/yamn/crandom"
	"github.com/crooks/yamn/keymgr"
	"github.com/luksen/maildir"
)

// serverPoolOutboundSend is intended to be run concurrently with the server
// daemon.  It sends messages from the pool at timed intervals until the
// daemon stops, and holds the pool lock all that time: a flush by another
// process between two batches would undo the mixing.
func serverPoolOutboundSend() {
	if cfg.Pool.Loop < 120 {
		log.Warnf(
			"Pool loop of %d Seconds is too short. "+
				"Adjusting to minimum of 120 Seconds.",
			cfg.Pool.Loop,
		)
		cfg.Pool.Loop = 120
	}
	sleepFor := time.Duration(cfg.Pool.Loop) * time.Second
	unlock, err := lockPool()
	if err != nil {
		log.Warnf("Not sending from the pool yet: %s", err)
	}
	for err != nil {
		rest(10 * time.Second)
		if stopping() {
			return
		}
		unlock, err = lockPool()
	}
	defer unlock()
	// Mail servers that don't answer hold up the retries, but not the mix.
	var wg sync.WaitGroup
	for _, send := range []func(){sendMix, sendUnmixed} {
		wg.Go(func() {
			for !stopping() {
				send()
				rest(sleepFor)
			}
		})
	}
	wg.Wait()
}

// errPoolLocked is returned by lockPool when another process is sending
// from the pool.
var errPoolLocked = errors.New("another yamn process is sending from the pool")

// sendPoolBatch is a single run's sending: one binomial mix batch, the
// retries and the replies, unless another process holds the pool lock.
func sendPoolBatch() {
	unlock, err := lockPool()
	if err != nil {
		log.Infof("Skipping this pool run: %s", err)
		return
	}
	defer unlock()
	var wg sync.WaitGroup
	wg.Go(sendUnmixed)
	sendMix()
	wg.Wait()
}

// sendMix sends one binomial mix batch from the pool.
func sendMix() {
	sendPoolFiles(binomialMix(), 0)
}

// sendUnmixed sends what isn't part of the mix: the retries that are due and
// remailer-* replies, which aren't anonymous.  At most maxRepliesPerBatch
// replies go at a time, and as many to remailer.pingers: their From can be
// forged to name mail servers that never answer.
func sendUnmixed() {
	replies := append(replyBatch(true), replyBatch(false)...)
	var wg sync.WaitGroup
	wg.Go(func() { sendPoolFiles(replies, 0) })
	// Start no retry later than this, so that newer ones get their turn.
	fast, slow := bySpeed(dueRetries())
	wg.Go(func() { sendPoolFiles(slow, smtpTimeout) })
	sendPoolFiles(fast, smtpTimeout)
	wg.Wait()
}

// maxRepliesPerBatch is how many remailer-* replies are sent at a time, one
// after the other with fewer workers.  With direct delivery each
// takes a minute or two at most (firstTimeout, and the same again for the text);
// the rest wait for the next time.
const maxRepliesPerBatch = 8

// A message whose delivery fails for now leaves the mix: its file is renamed
// from "m<random>" to "d<failures>-<random>".  It's no cover for the others,
// as its sender may know it from its recipient, and tried with every batch, a
// few messages to servers that never answer would hold up all mail until they
// expire.  The next tries follow retryWait, twice and then four times that
// after the last one, which is the file's modification time, and lateWait
// after maxFailures: anyone can name servers for an exit to bother.
//
// After a try of more than slowTry it's "d<failures>s-<random>" for good.
// Those have workers of their own, so that they only wait for each other, and
// more time: all others get no longer than a first attempt.
const (
	retryWait   = 15 * time.Minute
	lateWait    = 4 * time.Hour
	maxFailures = 9 // counted no further
)

var slowTry = 20 * time.Second // tests shorten it

// putOff renames the pool file after a failed delivery that took so long.
func putOff(filename string, took time.Duration) {
	failures, _ := splitPoolName(filename)
	mark := ""
	if isSlow(filename) || took > slowTry {
		mark = "s"
	}
	retryAs(filename, min(failures+1, maxFailures), mark)
}

// retryAs makes a pool file a retry, from now on, with that many failures.
func retryAs(filename string, failures int, mark string) {
	_, random := splitPoolName(filename)
	old := path.Join(cfg.Files.Pooldir, filename)
	name := path.Join(cfg.Files.Pooldir, fmt.Sprintf("d%d%s-%s", failures, mark, random))
	now := time.Now()
	// The time first: with its new name, the file is a retry.
	err := os.Chtimes(old, now, now)
	if err == nil {
		err = os.Rename(old, name)
	}
	if err != nil {
		log.Warnf("%s: putting off its delivery failed: %s", filename, err)
	}
	note := unsaved.get(filename)
	note.tried = err != nil
	unsaved.set(filename, note)
}

// splitPoolName splits the name of an outbound pool file into the number of
// failed deliveries (up to maxFailures) and its random part, which stays the
// same.
func splitPoolName(filename string) (failures int, random string) {
	n, rest, ok := strings.Cut(filename, "-")
	if !ok || !strings.HasPrefix(n, "d") {
		return 0, strings.TrimPrefix(filename, "m")
	}
	failures, _ = strconv.Atoi(strings.TrimSuffix(n[1:], "s"))
	return failures, rest
}

// isSlow reports whether a try to deliver the pool file took longer than
// slowTry (see putOff).
func isSlow(filename string) bool {
	n, _, ok := strings.Cut(filename, "-")
	return ok && strings.HasSuffix(n, "s")
}

// bySpeed takes the slow ones out of names.
func bySpeed(names []string) (fast, slow []string) {
	for _, name := range names {
		if isSlow(name) {
			slow = append(slow, name)
		} else {
			fast = append(fast, name)
		}
	}
	return
}

// At most this much mail waits for another try.  Anyone can send mail to
// servers that never answer, and a full disk stops the remailer.
const (
	maxRetryFiles = 100000
	maxRetryBytes = 1 << 30
)

// retryFile is a message that waits for another try.
type retryFile struct {
	name string
	due  time.Time
}

// retryFiles returns the messages that wait for another try, the one that has
// been due the longest first, so that each gets its turn when there are more
// than can be tried.  What is over the limits is deleted at random, the slow
// ones first: most of it is from whoever sends so much.
func retryFiles() (files []retryFile) {
	names, err := readDir(cfg.Files.Pooldir, "d")
	if err != nil {
		log.Warnf("Unable to access pool: %s", err)
		return
	}
	crandom.Shuffle(names)
	fast, slow := bySpeed(names)
	now := time.Now()
	var size int64
	deleted := 0
	for _, name := range append(fast, slow...) {
		if unsaved.finished(name) {
			// Not deleted yet, on a read-only disk.  If it counted, others
			// would be dropped in its place each time.
			poolFinish(name)
			continue
		}
		if unsaved.get(name).tried {
			// Its time is that of an earlier try, so it would be due each time.
			putOff(name, 0)
			continue
		}
		fi, err := os.Stat(path.Join(cfg.Files.Pooldir, name))
		if err != nil {
			continue
		}
		if size += fi.Size(); len(files) >= maxRetryFiles || size > maxRetryBytes {
			poolFinish(name)
			deleted++
			continue
		}
		failures, _ := splitPoolName(name)
		wait := retryWait << min(max(failures-1, 0), 2)
		if failures >= maxFailures {
			wait = lateWait
		}
		due := fi.ModTime().Add(wait)
		if fi.ModTime().After(now) {
			due = now // from a clock that was wrong
		}
		files = append(files, retryFile{name, due})
	}
	if deleted > 0 {
		log.Warnf("Deleted %d messages that couldn't be delivered, to keep at most %d and %d MB",
			deleted, maxRetryFiles, maxRetryBytes>>20)
	}
	slices.SortFunc(files, func(a, b retryFile) int { return a.due.Compare(b.due) })
	return
}

// dueRetries returns the pool files whose next try is due, in that order.
func dueRetries() (due []string) {
	now := time.Now()
	for _, f := range retryFiles() {
		if !f.due.After(now) {
			due = append(due, f.name)
		}
	}
	return
}

// poolWorkers returns how many pool files are sent at the same time.  Mail
// servers that are slow or never answer hold up one of them each, for a
// minute or two at the first attempt and up to smtpTimeout later, while the
// others carry on.  There are more where the senders choose the servers, with
// direct MX delivery and for .onion hosts, than for the one relay.
func poolWorkers() int {
	switch {
	case cfg.Mail.Outfile || strings.TrimSpace(cfg.Mail.Pipe) != "":
		return 4
	case usesSMTPRelay() && !onionDelivery():
		return 4
	}
	return 50
}

// sendPoolFiles sends the given pool files, poolWorkers at a time, and
// returns when all are done.  Large messages have fewer workers, but of their
// own, so that the others don't wait for them.  After limit, unless that's 0, it
// starts no other.  Names starting with "r" are remailer-* replies, the others
// outbound messages.
func sendPoolFiles(filenames []string, limit time.Duration) {
	start := time.Now()
	var large, others []string
	for _, name := range filenames {
		if info, err := os.Stat(path.Join(cfg.Files.Pooldir, name)); err == nil && info.Size() > largeBytes {
			large = append(large, name)
		} else {
			others = append(others, name)
		}
	}
	var wg sync.WaitGroup
	wg.Go(func() { sendFiles(large, largeWorkers, start, limit) })
	sendFiles(others, poolWorkers(), start, limit)
	wg.Wait()
}

// sendFiles sends pool files for sendPoolFiles, workers at a time.
func sendFiles(filenames []string, workers int, start time.Time, limit time.Duration) {
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for _, filename := range filenames {
		select {
		case sem <- struct{}{}:
		case <-stopCtx.Done():
		}
		if stopping() || limit > 0 && time.Since(start) >= limit {
			break
		}
		wg.Add(1)
		go func() {
			defer func() {
				if r := recover(); r != nil {
					// It would end the daemon again after every start.
					log.Errorf("%s: dropped, as sending it panicked: %v\n%s", filename, r, debug.Stack())
					poolFinish(filename)
				}
				<-sem
				wg.Done()
			}()
			if strings.HasPrefix(filename, "r") {
				sendReplyFile(filename)
			} else if tried := time.Now(); emailPoolFile(filename) {
				putOff(filename, time.Since(tried))
			}
		}()
	}
	wg.Wait()
}

// writeReplyToPool stores a remailer-* reply in the pool, to be sent by
// sendReplyFile.
// At most maxPooledReplies remailer-* replies wait in the pool: they leave
// maxRepliesPerBatch per batch, and under a flood of forged requests more
// would only grow the pool and keep a genuine reply waiting for days.
// Those to remailer.pingers have room of their own.
func writeReplyToPool(msg []byte, pinger bool) error {
	prefix := "r"
	if pinger {
		prefix = pingerMark
	}
	if n := len(poolReplies(pinger, false)); n >= maxPooledReplies {
		return fmt.Errorf("%d replies already wait to be sent", n)
	}
	_, err := writePoolFile(prefix, msg)
	return err
}

const maxPooledReplies = 32

// The names of replies start with "r", or with pingerMark if they go to one of
// remailer.pingers.  For the second try, againMark takes the place of the "r".
const (
	pingerMark = "rp-"
	againMark  = "r1-"
)

// poolReplies returns the pooled replies to pingers or to others that weren't
// tried yet, or that wait for their second try.
func poolReplies(pingers, again bool) (names []string) {
	names, _ = readDir(cfg.Files.Pooldir, "r")
	return slices.DeleteFunc(names, func(name string) bool {
		rest, second := strings.CutPrefix(name, againMark)
		if second {
			name = "r" + rest
		}
		return second != again || strings.HasPrefix(name, pingerMark) != pingers
	})
}

// replyBatch returns the replies to pingers or to others to be sent now.  Up to
// half of them are those whose first try was retryWait ago, the oldest first, or
// more if there are fewer new ones.
func replyBatch(pingers bool) []string {
	first := poolReplies(pingers, false)
	tried := make(map[string]time.Time)
	again := slices.DeleteFunc(poolReplies(pingers, true), func(name string) bool {
		info, err := os.Stat(path.Join(cfg.Files.Pooldir, name))
		if err != nil {
			return true
		}
		tried[name] = info.ModTime()
		age := time.Since(info.ModTime())
		return age >= 0 && age < retryWait
	})
	slices.SortFunc(again, func(a, b string) int { return tried[a].Compare(tried[b]) })
	n := min(len(again), max(maxRepliesPerBatch/2, maxRepliesPerBatch-len(first)))
	return append(again[:n], first[:min(len(first), maxRepliesPerBatch-n)]...)
}

var replyAgainLock sync.Mutex

// replyAgain keeps a reply that couldn't be delivered for a second try, as a
// pinger's mail server may put off all mail from strangers at first.  There is
// only one: the request's From can be forged.  As many can wait for it as for
// the first, apart from those, so that a flood of forged requests to servers
// that don't answer takes no more room from the others.
func replyAgain(filename string) bool {
	replyAgainLock.Lock() // several workers count at the same time
	defer replyAgainLock.Unlock()
	if strings.HasPrefix(filename, againMark) || len(poolReplies(strings.HasPrefix(filename, pingerMark), true)) >= maxPooledReplies {
		return false
	}
	old, now := path.Join(cfg.Files.Pooldir, filename), time.Now()
	if err := os.Chtimes(old, now, now); err != nil {
		return false
	}
	return os.Rename(old, path.Join(cfg.Files.Pooldir, againMark+strings.TrimPrefix(filename, "r"))) == nil
}

// sendReplyFile sends a pooled remailer-* reply to its To address and
// deletes it, unless it gets another try.
func sendReplyFile(filename string) {
	kept := false
	defer func() {
		if !kept {
			poolFinish(filename)
		}
	}()
	if unsaved.finished(filename) {
		return
	}
	content, err := os.ReadFile(path.Join(cfg.Files.Pooldir, filename))
	if err != nil {
		log.Warnf("Failed to read reply %s: %s", filename, err)
		return
	}
	msg, err := mail.ReadMessage(bytes.NewReader(content))
	if err != nil {
		log.Warnf("Reply %s is not a mail: %s", filename, err)
		return
	}
	to, err := mail.ParseAddress(msg.Header.Get("To"))
	if err != nil {
		log.Warnf("Reply %s has no valid To: %s", filename, err)
		return
	}
	if _, err = mailRecipients(content, []string{to.Address}, min(smtpTimeout, firstTimeout)); err != nil {
		if temporary := !errors.Is(err, errPermanent); temporary && stopping() {
			kept = true // as it is: this was no try
			log.Infof("Reply %s waits for the next start: %s", filename, logKinds(err))
		} else if kept = temporary && replyAgain(filename); kept {
			log.Infof("Failed to send remailer-* reply %s, trying it once more later: %s", filename, logKinds(err))
		} else {
			log.Warnf("Failed to send remailer-* reply %s: %s", filename, logKinds(err))
		}
		log.Tracef("Reply %s: %s", filename, err)
	}
}

// poolLockWait is how long a flush waits for another process that sends from
// the pool.  Tests shorten it.
var poolLockWait = time.Minute

// poolOutboundSend flushes the outbound pool.  This should only be performed
// on clients, where all messages should be sent instantly after creation.
func poolOutboundSend() (err error) {
	if cfg.Remailer.Daemon || flag.Daemon {
		// Flushing the pool would undo the daemon's mixing.
		log.Warn("Not flushing the pool: this is a daemon's configuration " +
			"(remailer.daemon or --daemon), and the daemon sends the pool")
		return
	}
	if !flag.Remailer {
		if _, err := os.Stat(cfg.Files.Secring); err == nil {
			log.Warnf("Not flushing the pool: a remailer has its keys in %s. If the pool is the "+
				"remailer's, your mail waits there with the others and may take several runs. A client "+
				"with a pool of its own needs secring: \"\" below files in its configuration.", cfg.Files.Secring)
			return nil
		}
	}
	unlock, err := lockPool()
	// Two clients can be sending at the same time, and the first may have read
	// the list of files before the second one's message came in.
	for end := time.Now().Add(poolLockWait); errors.Is(err, errPoolLocked) && time.Now().Before(end); {
		time.Sleep(100 * time.Millisecond)
		unlock, err = lockPool()
	}
	if err != nil {
		log.Warnf("Not flushing the pool, its mails wait for the next --send: %s", err)
		return
	}
	defer unlock()
	var filenames []string
	// Read all the pool files
	filenames, err = readDir(cfg.Files.Pooldir, "m")
	if err != nil {
		log.Warnf("Reading pool failed: %s", err)
		return
	}
	if flag.Remailer {
		// During normal operation, the pool shouldn't be flushed.
		log.Warn("Flushing outbound remailer pool")
	} else {
		cfg.Pool.MaxAge = min(cfg.Pool.MaxAge, clientMaxAge)
	}
	for _, f := range retryFiles() {
		filenames = append(filenames, f.name)
	}
	replies, _ := readDir(cfg.Files.Pooldir, "r")
	sendPoolFiles(append(filenames, replies...), 0)
	return
}

// clientMaxAge is how many days a client's packets can wait for --send.
// Remailers refuse them after 7 (remailer.max_age), the dates in a packet are up
// to 3 days older than the packet, and it needs some time on its way.
const clientMaxAge = 3

// emailPoolFile tries to email a given file from the Pool.  The file is then
// deleted, unless it has to be tried again.  It reports whether that's to be
// put off: a stop is no failure, but a message that has left in part doesn't
// belong in the mix any more.
func emailPoolFile(filename string) (failed bool) {
	if unsaved.finished(filename) {
		poolFinish(filename)
		return false
	}
	delFlag, err := mailPoolFile(path.Join(cfg.Files.Pooldir, filename))
	if errors.Is(err, errNewsLimit) {
		// Not a failure.  With ever longer waits, an article that has waited for
		// days would come after all those that are new when the next day begins.
		log.Debugf("%s: %s", filename, err)
		retryAs(filename, 1, "")
		return false
	}
	if err != nil {
		state := "kept for a retry"
		if delFlag {
			state = "dropped"
		}
		log.Warnf("%s: mailing failed, %s: %s", filename, state, logKinds(err))
		log.Tracef("%s: %s", filename, err)
		if delFlag {
			// If delFlag is true, we delete the file, even though
			// mailing failed.
			poolFinish(filename)
			stats.outDropped.Add(1)
		}
		var pe *pendingError
		partly := errors.As(err, &pe) && pe.todo < pe.total
		return !delFlag && (partly || !stopping())
	}
	stats.outMail.Add(1)
	poolFinish(filename)
	return false
}

// getBatchSize takes a Pool size and returns a corresponding batch size.  This
// is intended for use with Binomial Mix Pools.
func getBatchSize(poolSize int) int {
	/*
		poolSize         -  Number of files in the pool
		cfg.Pool.Size    -  Minimum messages to keep in pool
		cfg.Pool.MinSend -  Minimum number of messages to consider sending
		cfg.Pool.Rate    -  Percentage of Pool in the batch
	*/
	if poolSize < (cfg.Pool.Size + cfg.Pool.MinSend) {
		return 0
	}
	sendable := poolSize - cfg.Pool.Size
	rate := float32(cfg.Pool.Rate) / 100
	maxSend := max(1, int(float32(poolSize)*rate))
	return min(sendable, maxSend)
}

// binomialMix returns a subset of pool files to send: it considers
// getBatchSize(poolSize) random files (up to pool.rate percent of the pool)
// and sends each with probability batchSize/poolSize, so with rate 65 about
// 42 percent of a large pool leave per batch, and fewer of a small one.
func binomialMix() (batch []string) {
	poolFiles, err := readDir(cfg.Files.Pooldir, "m")
	if err != nil {
		log.Warnf("Unable to access pool: %s", err)
		return
	}
	poolFiles = slices.DeleteFunc(poolFiles, notNew)
	poolSize := len(poolFiles)
	batchSize := getBatchSize(poolSize)
	if batchSize == 0 {
		log.Tracef("Binomial Mix Pool: Size=%d", poolSize)
		// If the batch is empty, don't bother to process it.
		return
	}
	// Shuffle the slice of filenames now as we're only going to consider a
	// subset in the following loop.
	crandom.Shuffle(poolFiles)
	// Multiply probability by 255 as dice() returns 0-255.
	prob := int((float32(batchSize) / float32(poolSize)) * 255)
	// Test each pool filename against a biased coin-toss
	for _, s := range poolFiles[:batchSize] {
		if prob >= crandom.Dice() {
			batch = append(batch, s)
		}
	}
	log.Tracef(
		"Binomial Mix Pool: Size=%d, Batch=%d, Prob=%d/255, Sending=%d",
		poolSize,
		batchSize,
		prob,
		len(batch),
	)
	return
}

// notNew reports whether a message has been sent or tried before, although its
// file is still named like a new one: it couldn't be deleted or renamed, which
// is tried again here.  Such a message is no cover for the others.
func notNew(filename string) bool {
	switch note := unsaved.get(filename); {
	case note.finished:
		poolFinish(filename)
	case note.tried:
		putOff(filename, 0)
	default:
		return false
	}
	return true
}

// poolDelete deletes a given file from the pool and reports whether it's gone.
func poolDelete(filename string) bool {
	err := os.Remove(path.Join(cfg.Files.Pooldir, filename))
	if err != nil {
		log.Errorf("Failed to remove %s from %s\n", filename, cfg.Files.Pooldir)
	} else {
		log.Tracef("Deleted %s from Pool", filename)
	}
	return err == nil || errors.Is(err, os.ErrNotExist)
}

// poolFinish deletes a message that is done with.
func poolFinish(filename string) {
	unsaved.set(filename, unsavedNote{finished: !poolDelete(filename)})
}

// unsavedNotes has what couldn't be noted in the pool itself, by the random
// part of a file's name: on a full disk, or on one that went read-only after an
// error, every try would send a message again to those who have it.
type unsavedNotes struct {
	sync.Mutex
	files map[string]unsavedNote
}

type unsavedNote struct {
	finished bool     // sent or dropped, but not deleted
	tried    bool     // to be put off, but not renamed
	done     []string // recipients that are done with
}

var unsaved = unsavedNotes{files: make(map[string]unsavedNote)}

// set replaces the note on a file; an empty one is forgotten.
func (u *unsavedNotes) set(filename string, note unsavedNote) {
	u.Lock()
	defer u.Unlock()
	_, random := splitPoolName(filename)
	if delete(u.files, random); note.finished || note.tried || len(note.done) > 0 {
		u.files[random] = note
	}
}

func (u *unsavedNotes) get(filename string) unsavedNote {
	u.Lock()
	defer u.Unlock()
	_, random := splitPoolName(filename)
	return u.files[random]
}

func (u *unsavedNotes) finished(filename string) bool { return u.get(filename).finished }

// maxMaildirRead caps how many bytes processMail reads from one Maildir file.
const maxMaildirRead = 1 << 20

// readMaildirEntry reads a Maildir file, at most maxMaildirRead bytes of it, and
// parses its headers and body.  An error
// without a rejectReason is a local problem, such as too many open files.
func readMaildirEntry(dir maildir.Dir, key string) (head mail.Header, msg []byte, rejectReason string, err error) {
	filename, err := dir.Filename(key)
	if err != nil {
		return nil, nil, "", err
	}
	f, err := os.Open(filename)
	if err != nil {
		return nil, nil, "", err
	}
	defer f.Close()
	// Read before it is parsed: an error from here on is the mail's fault.
	content, err := io.ReadAll(io.LimitReader(f, maxMaildirRead))
	if err != nil {
		return nil, nil, "", err
	}
	mailMsg, err := mail.ReadMessage(bytes.NewReader(content))
	if err != nil {
		return nil, nil, "getting headers failed", err
	}
	head = mailMsg.Header
	subject := strings.TrimSpace(strings.ToLower(head.Get("Subject")))
	if strings.HasPrefix(subject, "remailer-") {
		return head, nil, "", nil
	}
	msg, err = stripArmor(mailMsg.Body)
	if err != nil {
		return head, nil, "not a yamn message", err
	}
	if msg == nil {
		return head, nil, "dearmor returned zero bytes", nil
	}
	return head, msg, "", nil
}

// processMail reads the Remailer's Maildir and processes the content
func processMail(secret *keymgr.Secring) (err error) {
	dir := maildir.Dir(cfg.Files.Maildir)
	// Move new mail to cur, then read everything in cur.  If Unseen fails
	// part way, the messages it already moved are still in cur; they'd
	// never be read if only its result were used.  Processed mail is
	// deleted or moved to .rejected, so cur holds nothing else.
	if _, err = dir.Unseen(); err != nil {
		log.Warnf("Reading %s/new: %s", cfg.Files.Maildir, err)
	}
	keys, err := dir.Keys()
	if err != nil {
		log.Warnf("Reading %s/cur: %s", cfg.Files.Maildir, err)
		return
	}
	newMsgs := len(keys)
	if newMsgs == 0 {
		// Nothing to do, move along!
		return
	}
	log.Tracef(
		"Reading %d messages from %s\n",
		newMsgs,
		cfg.Files.Maildir,
	)
	rejected := false
	for _, key := range keys {
		if stopping() || dbFailed && reopenDBs() != nil {
			break
		}
		// Increment inbound Email counter
		stats.inMail.Add(1)
		head, msg, rejectReason, rerr := readMaildirEntry(dir, key)
		if rejectReason != "" {
			if rejectReason == "not a yamn message" {
				// From and Subject (often a bounce of delivered mail, quoting
				// its recipient) only at trace level.
				log.Tracef("%s: not a yamn message, From=%q, Subject=%q", key, head.Get("From"), head.Get("Subject"))
			}
			rejectMail(dir, key, rejectReason, rerr)
			rejected = true
			continue
		}
		if rerr != nil {
			// Without the file's name: all of them can have the problem.
			if pe := (*os.PathError)(nil); errors.As(rerr, &pe) {
				rerr = pe.Err
			}
			dailyWarn(time.Now(), "Keeping mail that can't be read: "+rerr.Error())
			requeueMail(dir, key)
			continue
		}
		// The Subject determines if the message needs remailer-foo handling
		subject := strings.TrimSpace(strings.ToLower(head.Get("Subject")))
		if strings.HasPrefix(subject, "remailer-") {
			// It's a remailer-foo request
			err = remailerFoo(subject, head.Get("From"))
			if err == nil {
				// Increments stats counter
				stats.inRemFoo.Add(1)
			} else {
				log.Info(err)
			}
			err = dir.Purge(key)
			if err != nil {
				log.Warnf(
					"Cannot delete remailer-foo mail: %s",
					err,
				)
			}
			// Nothing else to do, move on to the next message
			continue
		}
		err = decodeSafely(msg, secret)
		if errors.Is(err, errPoolWrite) {
			// A local problem, so keep the mail for the next run.
			logKept(key, err)
			requeueMail(dir, key)
			continue
		}
		logDecodeError(err, log.Info)
		err = dir.Purge(key)
		if err != nil {
			log.Warnf("Cannot delete mail: %s", err)
		}
	} // Maildir keys loop
	if rejected {
		trimRejected()
	}
	return
}

// logKept logs that a packet waits for the next run because of err.  Without
// a keyring that can be for hours, so then it's once a day.
func logKept(name string, err error) {
	if errors.Is(err, errNoKeyring) {
		dailyWarn(time.Now(), "Keeping packets for later: "+err.Error())
		return
	}
	log.Warnf("%s: keeping the packet: %s", name, err)
}

// requeueMail moves a message back from cur to new in the Maildir, so the
// next processMail run reads it again.
func requeueMail(dir maildir.Dir, key string) {
	filename, err := dir.Filename(key)
	if err == nil {
		err = os.Rename(filename, path.Join(string(dir), "new", key))
	}
	if err != nil {
		log.Warnf("%s: moving it back to new failed: %s", key, err)
	}
}

// rejectedMaildir is a Maildir++ subfolder for incoming mail that isn't a
// yamn message (spam, abuse complaints, bounces...).  Operators can read it
// with a mail client; expireRejected deletes old messages from it.
func rejectedMaildir() maildir.Dir {
	return maildir.Dir(path.Join(cfg.Files.Maildir, ".rejected"))
}

// rejectMail moves a message that can't be processed from the remailer's
// Maildir to the rejected folder.  If that fails, the message stays where it
// is.
//
// The parser's error, which can quote a line of the mail (a recipient, a
// subject), is logged at trace level only.
func rejectMail(dir maildir.Dir, key, reason string, detail error) {
	if detail != nil {
		log.Tracef("%s: %s: %s", key, reason, detail)
	}
	rejected := rejectedMaildir()
	err := rejected.Create()
	if err == nil {
		err = dir.Move(rejected, key)
	}
	if err != nil {
		log.Warnf("%s: %s. Moving it to %s failed: %s", key, reason, rejected, err)
		return
	}
	log.Infof("%s: %s. Moved to %s", key, reason, rejected)
}

// expireRejected deletes messages in the rejected Maildir folder that are
// older than pool.rejected_age days.
func expireRejected() {
	deleted := 0
	for _, sub := range []string{"cur", "new"} {
		// The folder only exists once a message has been rejected.
		deleted += expireFiles(path.Join(string(rejectedMaildir()), sub), "", cfg.Pool.RejectedAge)
	}
	if deleted > 0 {
		log.Infof("Deleted %d rejected mails older than %d days", deleted, cfg.Pool.RejectedAge)
	}
	trimRejected()
}

// At most this much rejected mail is kept.  Anyone can send it, and a full
// disk stops the remailer.
const (
	maxRejectedMails = 10000
	maxRejectedBytes = 256 << 20
)

// trimRejected deletes the oldest rejected mails over these limits.
func trimRejected() {
	type rejectedMail struct {
		file string
		info os.FileInfo
	}
	var mails []rejectedMail
	for _, sub := range []string{"cur", "new"} {
		dir := path.Join(string(rejectedMaildir()), sub)
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if info, err := e.Info(); err == nil && !e.IsDir() {
				mails = append(mails, rejectedMail{path.Join(dir, e.Name()), info})
			}
		}
	}
	slices.SortFunc(mails, func(a, b rejectedMail) int { return b.info.ModTime().Compare(a.info.ModTime()) })
	var size int64
	deleted := 0
	for i, m := range mails {
		if i < maxRejectedMails && size+m.info.Size() <= maxRejectedBytes {
			size += m.info.Size()
			continue
		}
		if err := os.Remove(m.file); err != nil {
			log.Warnf("Failed to delete a rejected mail: %s", err)
			continue
		}
		deleted++
	}
	if deleted > 0 {
		log.Warnf("Deleted the %d oldest rejected mails, to keep at most %d and %d MB",
			deleted, maxRejectedMails, maxRejectedBytes>>20)
	}
}

// expirePool deletes outbound messages older than pool.max_age days.
// mailPoolFile refuses to send them, but gets to see them only when the pool
// holds enough messages for a batch.
func expirePool() {
	n := expireFiles(cfg.Files.Pooldir, "m", cfg.Pool.MaxAge)
	n += expireFiles(cfg.Files.Pooldir, "d", cfg.Pool.MaxAge)
	if n > 0 {
		log.Infof("Deleted %d outbound messages older than %d days", n, cfg.Pool.MaxAge)
	}
}

// expireFiles deletes the files in dir that are older than days and whose
// names start with prefix, and returns how many.
func expireFiles(dir, prefix string, days int) (deleted int) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	maxAge := time.Duration(days) * 24 * time.Hour
	for _, e := range entries {
		info, err := e.Info()
		if err != nil || e.IsDir() || !strings.HasPrefix(e.Name(), prefix) || time.Since(info.ModTime()) <= maxAge {
			continue
		}
		if err := os.Remove(path.Join(dir, e.Name())); err != nil {
			log.Warnf("Failed to delete the expired %s: %s", e.Name(), err)
			continue
		}
		unsaved.set(e.Name(), unsavedNote{})
		deleted++
	}
	return
}

// logDecodeError logs an error from decoding a received message with logf.
// A duplicate packet is normal (see errDuplicatePacket), so it's only logged
// at Trace level.  Based on lampeh/yamn 0f2038d "duplicate messsages are not
// worth a warning".
func logDecodeError(err error, logf func(...interface{})) {
	switch {
	case err == nil:
	case errors.Is(err, errDuplicatePacket):
		log.Trace("Discarding duplicate packet: another copy was already processed")
	default:
		logf(err)
	}
}

// processInpool is similar to processMail but reads the Inbound Pool
func processInpool(prefix string, secret *keymgr.Secring) {
	poolFiles, err := readDir(cfg.Files.Pooldir, prefix)
	if err != nil {
		log.Warnf("Unable to access inbound pool: %s", err)
		return
	}
	poolSize := len(poolFiles)
	processed := 0
	for _, f := range poolFiles {
		if stopping() || dbFailed && reopenDBs() != nil {
			break
		}
		filename := path.Join(cfg.Files.Pooldir, f)
		msg := make([]byte, messageBytes)
		msg, err = os.ReadFile(filename)
		if err != nil {
			log.Warnf("Failed to read %s from pool: %s", f, err)
			continue
		}
		err = decodeSafely(msg, secret)
		if errors.Is(err, errPoolWrite) {
			// Keep the file to try again on the next run.
			logKept(f, err)
			continue
		}
		logDecodeError(err, log.Warn)
		poolDelete(f)
		processed++
	}
	if poolSize > 0 {
		log.Tracef("Inbound pool processing complete. Read=%d, Decoded=%d",
			poolSize, processed)
	}
}

// randPoolFilename returns a random filename with a given prefix.  This should
// be used in all instances where a new pool file is required.
func randPoolFilename(prefix string) (fqfn string) {
	for {
		outfileName := prefix + hex.EncodeToString(crandom.Randbytes(7))
		fqfn = path.Join(cfg.Files.Pooldir, outfileName)
		_, err := os.Stat(fqfn)
		if err != nil {
			// For once we want an error (indicating the file
			// doesn't exist)
			break
		}
	}
	return
}

// errPoolWrite marks a failure to store a file in the pool.  That's a local
// problem (disk full, permissions), not a bad message, so the message is
// kept where it came from and processed again later.
var errPoolWrite = errors.New("pool write failed")

// poolTempPrefix starts the names of pool files that are still being
// written.  No pool reader looks for it.
const poolTempPrefix = ".tmp-"

// writePoolFile stores content as a new pool file and returns its name.
// Supported prefixes:
//
//	m        outbound message (final or intermediate), then d if it has to
//	         be tried again (see putOff)
//	i        inbound message (destined for this remailer)
//	p        partial message chunk needing assembly
//	outfile- delivered message (mail.outfile)
//
// The content goes to a temporary file (mode 0600, created exclusively) that
// is synced and then renamed, so a pool reader never sees a partial file and
// a crash leaves none behind.
func writePoolFile(prefix string, content ...[]byte) (filename string, err error) {
	fqfn := randPoolFilename(prefix)
	if err = writePoolFileAs(fqfn, content...); err != nil {
		return "", err
	}
	_, filename = path.Split(fqfn)
	return filename, nil
}

// writePoolFileAs atomically writes content to the pool file fqfn, replacing
// it if it exists, in the same way as writePoolFile.
func writePoolFileAs(fqfn string, content ...[]byte) (err error) {
	tmp, err := os.CreateTemp(cfg.Files.Pooldir, poolTempPrefix+"*")
	if err != nil {
		return fmt.Errorf("%w: %w", errPoolWrite, err)
	}
	defer func() {
		if err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			err = fmt.Errorf("%w: %w", errPoolWrite, err)
		}
	}()
	for _, c := range content {
		if _, err = tmp.Write(c); err != nil {
			return
		}
	}
	if err = tmp.Sync(); err != nil {
		return
	}
	if err = tmp.Close(); err != nil {
		return
	}
	if err = os.Rename(tmp.Name(), fqfn); err != nil {
		return
	}
	// Sync the directory too, so the new name survives a crash.
	if d, derr := os.Open(cfg.Files.Pooldir); derr == nil {
		d.Sync()
		d.Close()
	}
	return nil
}

// cleanPoolTemp deletes temporary pool files left behind by a crash.
func cleanPoolTemp() {
	names, err := readDir(cfg.Files.Pooldir, poolTempPrefix)
	if err != nil {
		return
	}
	for _, name := range names {
		fqfn := path.Join(cfg.Files.Pooldir, name)
		info, err := os.Stat(fqfn)
		if err == nil && time.Since(info.ModTime()) > 24*time.Hour {
			os.Remove(fqfn)
		}
	}
}

// internalHeader returns the internal Yamn-Pooled-Date line that starts
// every pooled message.
func internalHeader() []byte {
	buf := new(bytes.Buffer)
	writeInternalHeader(buf)
	return buf.Bytes()
}

// writeMessageToPool requires a recipient address (another remailer) and a
// payload (that gets Base64 armored).
func writeMessageToPool(sendTo string, payload []byte) error {
	// Build the mail first, so nothing is pooled if it's refused.
	mail := new(bytes.Buffer)
	if err := writeYamnMail(mail, sendTo, payload); err != nil {
		return err
	}
	_, err := writePoolFile("m", internalHeader(), mail.Bytes())
	return err
}

// deliverToMaildir stores incoming mail (-R, --read-mail) in the remailer's
// Maildir.  data is a single mail, or the output of --stdout, which is split
// into one Maildir message per mail.
func deliverToMaildir(dir maildir.Dir, data []byte) (delivered int, err error) {
	mails := [][]byte{data}
	if bytes.HasPrefix(data, []byte(mboxSeparator)) {
		mails = splitMbox(data)
	} else if isMbox(data) {
		// MTAs start a mail for a command with a "From sender date" line, but
		// don't escape such lines in the mail itself, so it's no mbox: every
		// one of them would become a mail.
		_, mails[0], _ = bytes.Cut(data, []byte("\n"))
	}
	for _, mail := range mails {
		d, err := dir.NewDelivery()
		if err != nil {
			return delivered, err
		}
		if _, err := d.Write(mail); err != nil {
			d.Abort()
			return delivered, err
		}
		if err := d.Close(); err != nil {
			return delivered, err
		}
		delivered++
	}
	return delivered, nil
}

// writePlainToPool writes a plaintext file to the pool and returns the filename
func writePlainToPool(payload []byte, prefix string) (filename string, err error) {
	return writePoolFile(prefix, internalHeader(), payload)
}
