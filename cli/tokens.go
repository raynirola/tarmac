// API tokens: listing them with their scope and expiry, making one (full or read-only,
// for some number of days) and revoking one.

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// tokensUsage is how tarmac tokens is used.
const tokensUsage = "usage: tarmac tokens [list | create <name> [--read-only] [--days n] | revoke <id>]"

// apiToken is an API token as the API lists it.
type apiToken struct {
	ID, Name, Scope string
	CreatedAt       string `json:"created_at"`
	ExpiresAt       string `json:"expires_at"`
	LastUsedAt      string `json:"last_used_at"`
	Current         bool
	Token           string // only when just made
	// ExpiryCapped, when just made, says it expires early: no later than the token
	// (e.g. this login's) that made it.
	ExpiryCapped bool `json:"expiry_capped"`
}

// tokensCmd lists the user's API tokens, creates one (printed once), or revokes one.
func tokensCmd(args []string) error {
	flags := flag.NewFlagSet("tokens", flag.ExitOnError)
	readOnly := flags.Bool("read-only", false, "the token can only read, as a viewer")
	days := flags.Int("days", 0, "days until it expires (default: the platform's, usually 90)")
	pos := parseFlags(flags, args)
	switch {
	case len(pos) == 0 || pos[0] == "list":
		return listTokens()
	case pos[0] == "create" && len(pos) >= 2:
		return createToken(strings.Join(pos[1:], " "), *readOnly, *days)
	case pos[0] == "revoke" && len(pos) == 2:
		if err := sendJSON(http.MethodDelete, "/v1/tokens/"+url.PathEscape(pos[1]), nil, nil); err != nil {
			return err
		}
		fmt.Println("Revoked", pos[1])
		return nil
	}
	return errors.New(tokensUsage)
}

// listTokens prints the user's tokens that haven't expired.
func listTokens() error {
	var ts []apiToken
	if err := getJSON("/v1/tokens", &ts); err != nil {
		return err
	}
	tw := table()
	fmt.Fprintln(tw, "TOKEN\tNAME\tACCESS\tCREATED\tLAST USED\tEXPIRES")
	for _, t := range ts {
		name := t.Name
		if t.Current {
			name += " (this one)"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, name, orDash(t.Scope), ago(t.CreatedAt), orDash(ago(t.LastUsedAt)), day(t.ExpiresAt))
	}
	return tw.Flush()
}

// createToken makes a token named name and prints it once, with when it expires.
func createToken(name string, readOnly bool, days int) error {
	body := map[string]any{"name": name}
	if readOnly {
		body["scope"] = "read"
	}
	if days != 0 {
		body["expires_in_days"] = days
	}
	var t apiToken
	if err := sendJSON(http.MethodPost, "/v1/tokens", body, &t); err != nil {
		return err
	}
	access := "full"
	if t.Scope == "read" {
		access = "read-only"
	}
	fmt.Printf("Created %s (%s, expires %s). It's shown once; store it as a secret, e.g. TARMAC_TOKEN in CI:\n\n  %s\n",
		t.ID, access, day(t.ExpiresAt), t.Token)
	if t.ExpiryCapped {
		fmt.Printf("\nIt expires early: a token can't outlive this login's. Make longer-lived tokens in the dashboard.\n")
	}
	return nil
}

// day writes an RFC 3339 timestamp as its date ("Feb 6, 2027"), or a dash if it doesn't
// parse.
func day(ts string) string {
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return "-"
	}
	return t.Local().Format("Jan 2, 2006")
}
