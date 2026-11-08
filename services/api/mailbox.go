// Mailboxes: the inbox an address reaches, which every limit on the email sent to an
// address, and on sign-ups, counts by. Many addresses reach one inbox: case doesn't
// matter, nor does a +tag (a+news@example.com is a@example.com), Unicode look-alikes of
// the same characters are one, a domain can be written in Unicode or punycode, and Gmail
// ignores dots and answers to googlemail.com too. So an address is reduced to its
// mailbox (mailboxKey) and stored with it next to every account, confirmation link and
// invitation, and limits count rows by that column, under a lock on the mailbox
// (lockMailKeys) so parallel requests can't slip past.
//
// A +tag is dropped for every domain, though a few providers deliver a+b and a to
// different people: counting two people as one only makes a limit tighter for them,
// while counting one inbox as many would let it be flooded.
//
// Accounts are still made per address: two accounts whose addresses reach one mailbox
// may both exist (people do keep a+work@ and a@ apart, and the +tag rule is a guess
// for most domains). Sign-ups are limited per mailbox instead: a mailbox gets at most
// signupsPerMailbox password accounts that aren't confirmed yet in signupWindow
// (createUser), and its confirmation emails are counted together, so the variants can't
// be used to make accounts, or send confirmation emails, in bulk. The window is short so
// that someone making unconfirmed variants of an address can't keep its owner from
// signing up for long, and each account keeps a share of confirmation emails of its own
// that the variants can't use up (verify_limits.go).

package main

import (
	"strings"
	"time"

	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

// signupsPerMailbox is how many unconfirmed password accounts one mailbox may get in
// signupWindow.
const (
	signupsPerMailbox = 3
	signupWindow      = time.Hour
)

// mailboxKey is the inbox email reaches: lowercase, its local part NFKC-normalized and
// without a +tag, its domain in ASCII (punycode) form, and for Gmail without the dots it
// ignores and with googlemail.com as gmail.com. Something that isn't an address is
// reduced as well as it can be.
func mailboxKey(email string) string {
	email = strings.TrimSpace(email)
	local, domain := email, ""
	if i := strings.LastIndexByte(email, '@'); i >= 0 {
		local, domain = email[:i], email[i+1:]
	}
	local, _, _ = strings.Cut(strings.ToLower(norm.NFKC.String(local)), "+")
	domain = strings.TrimSuffix(strings.ToLower(norm.NFC.String(domain)), ".")
	if ascii, err := idna.Lookup.ToASCII(domain); err == nil {
		domain = ascii
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, domain = strings.ReplaceAll(local, ".", ""), "gmail.com"
	}
	return local + "@" + domain
}
