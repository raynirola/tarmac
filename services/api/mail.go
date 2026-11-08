// Email: invitations, password resets and address confirmations; the codes and notices
// that protect an account are in mail_account.go. Mail goes to an SMTP server
// (SMTP_ADDR); in development that's Mailpit from compose.yaml, which catches everything
// and shows it at http://localhost:8025. SMTP_ADDR=off logs each message's recipient and
// subject instead of sending it, never its body, with the links and codes in it.

package main

import (
	"bytes"
	"fmt"
	"log/slog"
	"mime"
	"net"
	"net/mail"
	"net/smtp"
	"strings"
	"time"
)

// mailer sends email through an SMTP server, or only logs it when addr is "off".
type mailer struct {
	addr     string // host:port, or "off"
	from     mail.Address
	username string
	password string
	// outbox, when set (by tests), gets every message instead of SMTP or the log.
	outbox func(to, subject, body string)
}

// newMailer configures mail from SMTP_ADDR, SMTP_USERNAME, SMTP_PASSWORD and MAIL_FROM;
// a MAIL_FROM that isn't an address is fatal.
func newMailer() mailer {
	from, err := mail.ParseAddress(env("MAIL_FROM", "tarmac <no-reply@tarmac.localhost>"))
	if err != nil {
		fatal("MAIL_FROM", err)
	}
	return mailer{addr: env("SMTP_ADDR", "localhost:1025"), from: *from,
		username: env("SMTP_USERNAME", ""), password: env("SMTP_PASSWORD", "")}
}

// enabled reports whether mail is sent (SMTP_ADDR isn't "off").
func (m mailer) enabled() bool { return m.addr != "off" }

// send delivers a plain-text message to one address. Callers validate to; the subject
// is stripped of line breaks so user-supplied names can't add headers.
func (m mailer) send(to, subject, body string) error {
	rcpt, err := mail.ParseAddress(to)
	if err != nil {
		return fmt.Errorf("recipient %q: %w", to, err)
	}
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)
	if m.outbox != nil {
		m.outbox(rcpt.Address, subject, body)
		return nil
	}
	if !m.enabled() {
		slog.Info("email (SMTP_ADDR=off, not sent)", "to", rcpt.Address, "subject", subject)
		return nil
	}
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@tarmac>\r\n",
		m.from.String(), rcpt.String(), mime.QEncoding.Encode("utf-8", subject), time.Now().Format(time.RFC1123Z), newID())
	msg.WriteString("MIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\nContent-Transfer-Encoding: 8bit\r\n\r\n")
	msg.WriteString(strings.ReplaceAll(body, "\n", "\r\n"))

	var auth smtp.Auth
	if m.username != "" {
		host, _, _ := net.SplitHostPort(m.addr)
		auth = smtp.PlainAuth("", m.username, m.password, host)
	}
	return smtp.SendMail(m.addr, auth, m.from.Address, []string{rcpt.Address}, msg.Bytes())
}

// sendAsync sends in the background, logging failures; requests don't wait on SMTP. A
// test's outbox gets the message before sendAsync returns.
func (m mailer) sendAsync(to, subject, body string) {
	if m.outbox != nil {
		m.send(to, subject, body)
		return
	}
	go func() {
		if err := m.send(to, subject, body); err != nil {
			slog.Warn("sending email", "to", to, "subject", subject, "err", err)
		}
	}()
}

// inviteEmail is the subject and body of an invitation to workspace, as role. The text
// is fixed: the only words an inviter chooses are the workspace's name, in the body,
// without anything that looks like a link or an address (mailSafeName), so an
// invitation can't carry someone else's message.
func inviteEmail(workspace, role, link string) (subject, body string) {
	where := "a workspace"
	if name := mailSafeName(workspace); name != "" {
		where = "the workspace “" + name + "”"
	}
	return "You're invited to a workspace on tarmac",
		fmt.Sprintf(`You're invited to join %s on tarmac, as %s.

Accept the invitation:

  %s

The link works once and expires in 7 days. If you don't have an account yet, you'll
create one with this email address. From the CLI: tarmac join %s

If you weren't expecting this, you can ignore it.
`, where, role, link, link)
}

// resetEmail is the subject and body of a password reset email with its link.
func resetEmail(link string) (subject, body string) {
	return "Reset your tarmac password",
		fmt.Sprintf(`Someone (hopefully you) asked to reset the password for this tarmac account.

Choose a new password:

  %s

The link works once and expires in 1 hour. Resetting signs you out everywhere and
revokes your API tokens; make new ones for the CLI and CI afterwards.

If you didn't ask for this, ignore this email; your password stays the same.
`, link)
}

// verifyEmail is the subject and body of an email confirming the address, with its link.
func verifyEmail(link string) (subject, body string) {
	return "Confirm your email for tarmac",
		fmt.Sprintf(`Confirm this address for your tarmac account:

  %s

The link works once and expires in 24 hours. Until you confirm, you can't join
workspaces you're invited to.

If you didn't sign up for tarmac, ignore this email.
`, link)
}
