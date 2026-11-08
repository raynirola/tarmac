// Mailboxes: the inbox an address reaches, which every limit on the email sent to an
// address, and on sign-ups, counts by. Many addresses reach one inbox: case doesn't
// matter, nor does a +tag (a+news@example.com is a@example.com), a domain can be written
// in Unicode or punycode, and Gmail ignores dots and answers to googlemail.com too. So
// an address is reduced to its mailbox (mailboxKey) and stored with it next to every
// account, confirmation link and invitation, and limits count rows by that column,
// under a lock on the mailbox (lockMailKeys) so parallel requests can't slip past.
//
// A +tag is dropped for every domain, though a few providers deliver a+b and a to
// different people: counting two people as one only makes a limit tighter for them,
// while counting one inbox as many would let it be flooded.
//
// Accounts are still made per address: two accounts whose addresses reach one mailbox
// may both exist (people do keep a+work@ and a@ apart, and the +tag rule is a guess
// for most domains). Sign-ups are limited per mailbox instead: a mailbox gets at most
// signupsPerMailbox password accounts a day that aren't confirmed yet (createUser), and
// its confirmation emails are counted together, so the variants can't be used to make
// accounts, or send confirmation emails, in bulk.

package main

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

// signupsPerMailbox is how many unconfirmed password accounts one mailbox may get a day.
const signupsPerMailbox = 3

// mailboxKey is the inbox email reaches: lowercase (and Unicode-normalized), without a
// +tag, with the domain in its ASCII (punycode) form, and for Gmail without the dots it
// ignores and with googlemail.com as gmail.com. Something that isn't an address is
// reduced as well as it can be.
func mailboxKey(email string) string {
	email = norm.NFC.String(strings.ToLower(strings.TrimSpace(email)))
	local, domain := email, ""
	if i := strings.LastIndexByte(email, '@'); i >= 0 {
		local, domain = email[:i], email[i+1:]
	}
	local, _, _ = strings.Cut(local, "+")
	domain = strings.TrimSuffix(domain, ".")
	if ascii, err := idna.Lookup.ToASCII(domain); err == nil {
		domain = ascii
	}
	if domain == "gmail.com" || domain == "googlemail.com" {
		local, domain = strings.ReplaceAll(local, ".", ""), "gmail.com"
	}
	return local + "@" + domain
}

// backfillMailboxes sets the mailbox of the accounts, confirmation links and
// invitations whose address isn't plain ASCII. The migration that added the columns
// filled them in SQL, which can't convert a Unicode domain.
func backfillMailboxes(ctx context.Context, db *pgxpool.Pool) error {
	for _, t := range []struct{ table, key string }{{"users", "id"}, {"email_verifications", "token_hash"}, {"invitations", "id"}} {
		rows, err := db.Query(ctx, `SELECT `+t.key+`, email FROM `+t.table+` WHERE email ~ '[^\x01-\x7f]'`)
		if err != nil {
			return err
		}
		fix := map[string]string{}
		for rows.Next() {
			var key, email string
			if err := rows.Scan(&key, &email); err != nil {
				rows.Close()
				return err
			}
			fix[key] = mailboxKey(email)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for key, mailbox := range fix {
			if _, err := db.Exec(ctx, `UPDATE `+t.table+` SET mailbox = $2 WHERE `+t.key+` = $1 AND mailbox IS DISTINCT FROM $2`, key, mailbox); err != nil {
				return err
			}
		}
	}
	return nil
}
