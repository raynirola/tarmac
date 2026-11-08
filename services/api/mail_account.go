// Email that protects an account, always to its own confirmed address: the code that
// proves the address before a first second factor is enrolled (email_codes.go), and
// notices of changes to what protects it, so its owner hears of them even when they
// weren't the one making them. Every text is fixed and short, and says nothing of the
// platform's internals: no addresses, devices or names anyone else chose.
//
// Notices are limited per account (noticesPerHour, bursts of three times that), so
// nobody can use them to fill an inbox; a notice over the limit is logged, not sent.

package main

import (
	"fmt"
	"log/slog"
	"time"
)

// noticesPerHour is how many security notices one account is sent an hour, on average.
const noticesPerHour = 5

// accountNotice is a change to what protects an account that its owner is told about.
type accountNotice int

// The notices.
const (
	noticeFactorAdded      accountNotice = iota // an authenticator app or passkey was added
	noticeFactorRemoved                         // one was removed
	noticeRecoveryUsed                          // a recovery code signed in
	noticeOperatorReset                         // an operator removed every second factor
	noticeFailedCodes                           // many wrong second-factor codes in a row
	noticeFirstFactorAdded                      // two-factor authentication was turned on
)

// noticeEmail is the subject and body of notice n. signIn is the dashboard's sign-in
// page, which the operator-reset notice points to.
func noticeEmail(n accountNotice, signIn string) (subject, body string) {
	const footer = "\nIf this wasn't you, change your password now, and check the two-factor\nauthentication section of your account page.\n"
	switch n {
	case noticeFactorAdded:
		return "A sign-in method was added to your tarmac account",
			"An authenticator app or passkey was just added to your tarmac account.\n" + footer
	case noticeFactorRemoved:
		return "A sign-in method was removed from your tarmac account",
			"An authenticator app or passkey was just removed from your tarmac account, and\nit was signed out everywhere else.\n" + footer
	case noticeRecoveryUsed:
		return "A recovery code was used on your tarmac account",
			"One of your recovery codes was just used for your tarmac account. Each works\nonce; make new ones from your account page if you're running low.\n" + footer
	case noticeOperatorReset:
		return "Your tarmac two-factor authentication was reset",
			fmt.Sprintf("An operator removed every authenticator app, passkey and recovery code of your\ntarmac account, and signed it out everywhere. Sign in to set up a new one; we'll\nemail you a code to do it:\n\n  %s\n\nIf you didn't ask for this, change your password after signing in.\n", signIn)
	case noticeFailedCodes:
		return "Wrong two-factor codes on your tarmac account",
			"Several wrong two-factor codes were just entered for your tarmac account, after\nits password. Someone may know your password: change it from your account page.\n"
	case noticeFirstFactorAdded:
		return "Two-factor authentication is on for your tarmac account",
			"Two-factor authentication was just turned on for your tarmac account.\n" + footer
	}
	return "", ""
}

// notifyAccount emails u's confirmed address notice n, within the account's limit on
// notices. An unconfirmed address gets nothing: it may not be its owner's.
func (s *server) notifyAccount(u User, n accountNotice) {
	if !u.EmailVerified || u.Email == "" {
		return
	}
	if s.notices != nil && !s.notices.take(u.ID) {
		slog.Warn("too many security notices for an account; not sending another", "user", u.ID, "notice", int(n))
		return
	}
	subject, body := noticeEmail(n, s.dashboardURL+"/login")
	s.mail.sendAsync(u.Email, subject, body)
}

// newNoticeLimits is the per-account limit on security notices.
func newNoticeLimits() *tokenBuckets { return newTokenBuckets(noticesPerHour, time.Hour) }

// emailCodeEmail is the subject and body of an email carrying code, which proves the
// address before a first second factor is enrolled.
func emailCodeEmail(code string) (subject, body string) {
	return "Your tarmac sign-in code",
		fmt.Sprintf(`Someone signed in to your tarmac account with its password and is setting up
two-factor authentication. If that's you, enter this code:

  %s

It works once, for %d minutes. If it isn't you, don't share it with anyone, and
change your password: someone knows it.
`, code, int(emailCodeLifetime.Minutes()))
}
