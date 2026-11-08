// A test's outbox: the mail a server sends, caught (mailer.outbox) so tests can read
// the codes and links in it.

package main

import (
	"regexp"
	"slices"
	"sync"
	"testing"
)

// sentMail is one message a test's server sent.
type sentMail struct {
	To, Subject, Body string
}

// testOutbox holds the messages sent so far. It's safe for concurrent use.
type testOutbox struct {
	mu    sync.Mutex
	mails []sentMail
}

// catchMail makes s send its mail to a new outbox, and returns it.
func catchMail(s *server) *testOutbox {
	o := &testOutbox{}
	s.mail.outbox = func(to, subject, body string) {
		o.mu.Lock()
		defer o.mu.Unlock()
		o.mails = append(o.mails, sentMail{to, subject, body})
	}
	return o
}

// to lists the messages sent to address so far, oldest first.
func (o *testOutbox) to(address string) []sentMail {
	o.mu.Lock()
	defer o.mu.Unlock()
	var got []sentMail
	for _, m := range o.mails {
		if m.To == address {
			got = append(got, m)
		}
	}
	return got
}

// subjects lists the subjects of the messages sent to address so far.
func (o *testOutbox) subjects(address string) []string {
	var got []string
	for _, m := range o.to(address) {
		got = append(got, m.Subject)
	}
	return got
}

// got reports whether a message with subject went to address.
func (o *testOutbox) got(address, subject string) bool {
	return slices.Contains(o.subjects(address), subject)
}

// The patterns of what tests read from mail: an emailed code, and a confirmation link's
// token.
var (
	emailCodePattern  = regexp.MustCompile(`\b(\d{4} \d{4})\b`)
	verifyLinkPattern = regexp.MustCompile(`/verify/(tmv_[A-Za-z0-9_-]+)`)
)

// last is the first group of pattern in the newest message to address that has it, or
// fails t.
func (o *testOutbox) last(t *testing.T, address string, pattern *regexp.Regexp) string {
	t.Helper()
	mails := o.to(address)
	for i := len(mails) - 1; i >= 0; i-- {
		if m := pattern.FindStringSubmatch(mails[i].Body); m != nil {
			return m[1]
		}
	}
	t.Fatalf("no mail to %s matches %s; got %v", address, pattern, o.subjects(address))
	return ""
}
