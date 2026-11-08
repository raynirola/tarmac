//go:build e2e

// Reading the dev platform's mail from Mailpit (compose.yaml), which catches all of it:
// the suite's own sign-in needs the code emailed before a first second factor is set
// up, or the link that confirms a new account's address (signin_test.go).

package e2e

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

// mailpit is the Mailpit the platform under test sends its mail to (E2E_MAILPIT).
var mailpit = envOr("E2E_MAILPIT", "http://localhost:8025")

// The patterns the suite reads from mail: a code emailed before enrolling, and a
// confirmation link's token.
var (
	emailCodePattern  = regexp.MustCompile(`\b(\d{4} \d{4})\b`)
	verifyLinkPattern = regexp.MustCompile(`/verify/(tmv_[A-Za-z0-9_-]+)`)
)

// mailpitMessage is a message in Mailpit's search results.
type mailpitMessage struct {
	ID      string    `json:"ID"`
	Created time.Time `json:"Created"`
}

// getJSON decodes the JSON at Mailpit's path into out.
func getJSON(path string, out any) error {
	resp, err := http.Get(mailpit + path)
	if err != nil {
		return fmt.Errorf("no Mailpit at %s (E2E_MAILPIT): %w", mailpit, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("Mailpit %s: %s", path, resp.Status)
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// fromMail is the first group of pattern in the newest message to address since since
// that has it, waiting up to 30 seconds for one: the platform sends mail in the
// background.
func fromMail(address string, pattern *regexp.Regexp, since time.Time) (string, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		var found struct{ Messages []mailpitMessage }
		if err := getJSON("/api/v1/search?"+url.Values{"query": {"to:" + address}}.Encode(), &found); err != nil {
			return "", err
		}
		for _, m := range found.Messages { // newest first
			if m.Created.Before(since) {
				break
			}
			var msg struct{ Text string }
			if err := getJSON("/api/v1/message/"+m.ID, &msg); err != nil {
				return "", err
			}
			if got := pattern.FindStringSubmatch(msg.Text); got != nil {
				return got[1], nil
			}
		}
		if time.Now().After(deadline) {
			return "", fmt.Errorf("no mail to %s in Mailpit (%s) matches %s", address, mailpit, pattern)
		}
		time.Sleep(time.Second)
	}
}
