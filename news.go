// Posting exit messages to Usenet: an exit with news.server set posts a
// message that has a Newsgroups header and no mail recipient.

package main

import (
	"crypto/sha256"
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/mail"
	"net/textproto"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Masterminds/log-go"
)

// newsDropHeaders never reach the news server, whatever mail.allow_headers
// says: they control the server or claim an authority the sender hasn't got.
var newsDropHeaders = []string{
	"Control", "Also-Control", "Supersedes", "Replaces", "Approved",
	"Path", "Xref", "Injection-Info", "Injection-Date",
}

// newsGroups splits a Newsgroups or Followup-To value into group names.
func newsGroups(value string) (groups []string) {
	for _, g := range strings.Split(value, ",") {
		if g = strings.TrimSpace(g); g != "" && !slices.Contains(groups, g) {
			groups = append(groups, g)
		}
	}
	return
}

// newsGroupAllowed reports whether news.groups allows posting to group.  The
// last pattern that matches decides; one starting with "!" forbids.
func newsGroupAllowed(group string) (allowed bool) {
	for _, c := range group {
		if !isAlnum(c) && !strings.ContainsRune("+-_.", c) {
			return false
		}
	}
	for _, p := range cfg.News.Groups {
		p, forbid := strings.CutPrefix(p, "!")
		if ok, _ := path.Match(p, group); ok {
			allowed = !forbid
		}
	}
	return
}

// newsArticle turns the headers of an exit message into those of an article,
// or says why it can't be posted.  The errors are safe to log.
func newsArticle(h mail.Header) error {
	for _, k := range []string{"Newsgroups", "Followup-To"} {
		values, ok := h[k]
		if !ok {
			continue
		}
		if len(values) != 1 {
			return safeErrorf("more than one %s header", k)
		}
		groups := newsGroups(values[0])
		if k == "Followup-To" && len(groups) == 1 && groups[0] == "poster" {
			continue
		}
		if len(groups) == 0 {
			return safeErrorf("empty %s header", k)
		}
		if limit := cfg.News.MaxCrossposts; limit > 0 && len(groups) > limit {
			return safeErrorf("%d groups in %s exceed news.max_crossposts of %d", len(groups), k, limit)
		}
		for _, g := range groups {
			if !newsGroupAllowed(g) {
				return safeErrorf("a group in %s isn't allowed", k)
			}
		}
		h[k] = []string{strings.Join(groups, ",")}
	}
	for _, k := range newsDropHeaders {
		delete(h, k)
	}
	for _, k := range []string{"To", "Cc", "Bcc"} {
		delete(h, k)
	}
	subject := strings.TrimSpace(h.Get("Subject"))
	if subject == "" {
		h["Subject"] = []string{"(no subject)"}
	}
	// Old servers take such a subject as a control message.
	if strings.HasPrefix(strings.ToLower(subject), "cmsg ") {
		return safeErrorf("a subject starting with \"cmsg \" is a control message")
	}
	return nil
}

// newsMessageID derives the Message-ID from the pool file, so that a retry
// after a lost reply can't post the article a second time.
func newsMessageID(content []byte) string {
	sum := sha256.Sum256(content)
	return fmt.Sprintf("<%x@%s>", sum[:16], mailDomain())
}

// postPoolMessage posts the pool file filename, parsed as msg, to the news
// server.  delFlag says whether the file is done with.
func postPoolMessage(filename string, content []byte, msg *mail.Message) (delFlag bool, err error) {
	if aerr := newsArticle(msg.Header); aerr != nil {
		return true, safeErrorf("%s: not posting: %w", filename, aerr)
	}
	msg.Header["Message-Id"] = []string{newsMessageID(content)}
	article := assemble(*msg)
	if limit := cfg.News.MaxSize * 1024; limit > 0 && len(article) > limit {
		return true, safeErrorf("%s: not posting: the article exceeds news.max_size of %d kB", filename, cfg.News.MaxSize)
	}
	ok, err := newsCountAdd(1)
	if err != nil {
		return false, safeErrorf("%s: not posting: %w", filename, err)
	}
	if !ok {
		// An error, or emailPoolFile would delete the file.
		return false, safeErrorf("%s: news.max_per_day of %d reached", filename, cfg.News.MaxPerDay)
	}
	if err = nntpPost(article); err != nil {
		if _, cerr := newsCountAdd(-1); cerr != nil {
			log.Warnf("Saving the news post count: %s", cerr)
		}
		return errors.Is(err, errPermanent), safeErrorf("%s: posting failed: %w", filename, err)
	}
	log.Tracef("%s: posted", filename)
	return true, nil
}

var newsCountLock sync.Mutex

// newsCountAdd adds n to the number of articles posted today (UTC), kept in
// files.news_count.  It adds nothing and returns false if that would exceed
// news.max_per_day.
func newsCountAdd(n int) (bool, error) {
	if cfg.News.MaxPerDay <= 0 {
		return true, nil
	}
	newsCountLock.Lock()
	defer newsCountLock.Unlock()
	// No spaces: the file is read back with Sscan.
	today := time.Now().UTC().Format("20060102")
	count := 0
	b, err := os.ReadFile(cfg.Files.NewsCount)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	default:
		var day string
		var c int
		if _, err := fmt.Sscan(string(b), &day, &c); err == nil && day == today {
			count = c
		}
	}
	if n > 0 && count+n > cfg.News.MaxPerDay {
		return false, nil
	}
	tmp := cfg.Files.NewsCount + ".tmp"
	if err := os.WriteFile(tmp, fmt.Appendf(nil, "%s %d\n", today, max(0, count+n)), 0600); err != nil {
		return false, err
	}
	return true, os.Rename(tmp, cfg.Files.NewsCount)
}

// nntpPost posts article to news.server (RFC 3977, RFC 4643).  An error
// marked errPermanent means the server refused the article itself.  The
// errors carry the server's reply code, never its text, which may quote the
// article.
func nntpPost(article []byte) error {
	host, _, err := net.SplitHostPort(cfg.News.Server)
	if err != nil {
		return safeErrorf("news.server: %w", err)
	}
	var conn net.Conn
	if isOnion(host) {
		conn, err = torDial(cfg.Mail.TorSocks, cfg.News.Server, smtpTimeout)
	} else {
		conn, err = net.DialTimeout("tcp", cfg.News.Server, smtpTimeout)
	}
	if err != nil {
		return safeErrorf("connecting to the news server: %w", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(smtpTimeout)); err != nil {
		return safeErrorf("news server: %w", err)
	}
	if cfg.News.TLS {
		conn = tls.Client(conn, &tls.Config{
			ServerName:         host,
			RootCAs:            smtpRootCAs,
			InsecureSkipVerify: secureTransport(host),
		})
	}
	c := textproto.NewConn(conn)

	// reply reads a response and checks its code.
	reply := func(step string, want int) (int, error) {
		code, _, err := c.ReadCodeLine(want)
		if err != nil {
			if code != 0 {
				return code, safeErrorf("news server: %s: reply %d", step, code)
			}
			return 0, safeErrorf("news server: %s: %w", step, err)
		}
		return code, nil
	}
	send := func(step string, want int, format string, args ...any) (int, error) {
		if err := c.PrintfLine(format, args...); err != nil {
			return 0, safeErrorf("news server: %s: %w", step, err)
		}
		return reply(step, want)
	}

	// 200 and 201 (no posting until logged in) both greet.
	if _, err := reply("greeting", 20); err != nil {
		return err
	}
	if cfg.News.Username != "" {
		if _, err := send("user name", 381, "AUTHINFO USER %s", cfg.News.Username); err != nil {
			return err
		}
		if _, err := send("password", 281, "AUTHINFO PASS %s", cfg.News.Password); err != nil {
			return err
		}
	}
	if _, err := send("POST", 340, "POST"); err != nil {
		return err
	}
	w := c.DotWriter()
	if _, err := w.Write(article); err != nil {
		return safeErrorf("news server: sending the article: %w", err)
	}
	if err := w.Close(); err != nil {
		return safeErrorf("news server: sending the article: %w", err)
	}
	code, err := reply("article", 240)
	if err != nil {
		// 441: posting failed, a duplicate Message-ID included.
		if code == 441 {
			return safeErrorf("%w: %w", errPermanent, err)
		}
		return err
	}
	// The article is posted; a failing QUIT changes nothing.
	_ = c.PrintfLine("QUIT")
	return nil
}
