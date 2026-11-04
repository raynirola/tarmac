package main

// Email: invitations and password resets. Mail goes to an SMTP server (SMTP_ADDR); in
// development that's Mailpit from compose.yaml, which catches everything and shows it at
// http://localhost:8025. SMTP_ADDR=off logs messages instead of sending them.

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

type mailer struct {
	addr     string // host:port, or "off"
	from     mail.Address
	username string
	password string
}

func newMailer() mailer {
	from, err := mail.ParseAddress(env("MAIL_FROM", "neocloud <no-reply@neocloud.localhost>"))
	if err != nil {
		fatal("MAIL_FROM", err)
	}
	return mailer{addr: env("SMTP_ADDR", "localhost:1025"), from: *from,
		username: env("SMTP_USERNAME", ""), password: env("SMTP_PASSWORD", "")}
}

func (m mailer) enabled() bool { return m.addr != "off" }

// send delivers a plain-text message to one address. Callers validate to; the subject
// is stripped of line breaks so user-supplied names can't add headers.
func (m mailer) send(to, subject, body string) error {
	rcpt, err := mail.ParseAddress(to)
	if err != nil {
		return fmt.Errorf("recipient %q: %w", to, err)
	}
	subject = strings.NewReplacer("\r", " ", "\n", " ").Replace(subject)
	if !m.enabled() {
		slog.Info("email (SMTP_ADDR=off, not sent)", "to", rcpt.Address, "subject", subject)
		return nil
	}
	var msg bytes.Buffer
	fmt.Fprintf(&msg, "From: %s\r\nTo: %s\r\nSubject: %s\r\nDate: %s\r\nMessage-ID: <%s@neocloud>\r\n",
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

// sendAsync sends in the background, logging failures; requests don't wait on SMTP.
func (m mailer) sendAsync(to, subject, body string) {
	go func() {
		if err := m.send(to, subject, body); err != nil {
			slog.Warn("sending email", "to", to, "subject", subject, "err", err)
		}
	}()
}

func inviteEmail(inviter, workspace, role, link string) (subject, body string) {
	return fmt.Sprintf("%s invited you to %s on neocloud", inviter, workspace),
		fmt.Sprintf(`%s invited you to join %s on neocloud, as %s.

Accept the invitation:

  %s

The link works once and expires in 7 days. If you don't have an account yet, you'll
create one with this email address. From the CLI: neo join %s

If you weren't expecting this, you can ignore it.
`, inviter, workspace, role, link, link)
}

func resetEmail(link string) (subject, body string) {
	return "Reset your neocloud password",
		fmt.Sprintf(`Someone (hopefully you) asked to reset the password for this neocloud account.

Choose a new password:

  %s

The link works once and expires in 1 hour. Resetting signs you out of the dashboard
everywhere; API tokens keep working.

If you didn't ask for this, ignore this email; your password stays the same.
`, link)
}
