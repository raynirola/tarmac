// Workspace names: one short line, chosen by users and shown to other people (members,
// and invitees in their invitation email), so they can't carry links or hidden text.

package main

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// maxWorkspaceName is the most characters a workspace's name has.
const maxWorkspaceName = 64

// oneLine is name on one line: control and invisible formatting characters (line
// breaks, bidirectional overrides) turned into spaces or dropped, and runs of spaces
// collapsed.
func oneLine(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r) || unicode.IsSpace(r):
			return ' '
		case unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, name)
	return strings.Join(strings.Fields(name), " ")
}

// workspaceName is name made fit for a workspace: on one line (oneLine) and cut to
// maxWorkspaceName characters.
func workspaceName(name string) string {
	name = oneLine(name)
	if utf8.RuneCountInString(name) > maxWorkspaceName {
		name = strings.TrimSpace(string([]rune(name)[:maxWorkspaceName]))
	}
	return name
}

// checkWorkspaceName is a name someone typed for a workspace, on one line, or why it
// can't be one: empty, too long, or holding a link.
func checkWorkspaceName(name string) (string, error) {
	clean := oneLine(name)
	switch {
	case clean == "":
		return "", badRequestf("name the workspace")
	case utf8.RuneCountInString(clean) > maxWorkspaceName:
		return "", badRequestf("workspace names are at most %d characters", maxWorkspaceName)
	case looksLikeLink(clean):
		return "", badRequestf("workspace names can't contain links")
	}
	return clean, nil
}

// folded is text with compatibility forms made plain (NFKC: a fullwidth ．or ／ is a . or
// /, ｅ is e) and the ideographic full stop made a dot: browsers take both as the dot
// between a domain's labels.
func folded(text string) string {
	return strings.ReplaceAll(norm.NFKC.String(text), "。", ".")
}

// linkLike matches a URL, a host starting www., or a link scheme with something after
// it, like mailto:a or tel:+1800.
var linkLike = regexp.MustCompile(`://|www\.|\b(?:https?|ftp|file|mailto|tel|sms|callto|javascript|data):\S`)

// looksLikeLink reports whether text, folded and in lowercase, holds a link.
func looksLikeLink(text string) bool {
	return linkLike.MatchString(strings.ToLower(folded(text)))
}

// mailPunct is the punctuation a word of a workspace's name may have in an email: none
// that can join a host, an address or a path (. @ : / + and their lookalikes).
const mailPunct = "-_&'’(),!"

// mailSafeWord reports whether w is only letters, digits and mailPunct.
func mailSafeWord(w string) bool {
	return strings.IndexFunc(w, func(r rune) bool {
		return !unicode.In(r, unicode.L, unicode.M, unicode.Nd) && !strings.ContainsRune(mailPunct, r)
	}) < 0
}

// maxMailDigits is the most digits a workspace's name keeps in an email: enough for
// "Team 2026", too few for a phone number.
const maxMailDigits = 6

// mailSafeName is a workspace's name for an email to someone outside it: folded, with
// only its words that are letters, digits and a little punctuation (mailSafeWord), and
// none with digits if they add up to many, then fit (workspaceName). So the name can't
// point the reader to a site, an address or a phone number. It may be empty.
func mailSafeName(name string) string {
	var kept []string
	digits := 0
	for _, w := range strings.Fields(oneLine(folded(name))) {
		if mailSafeWord(w) {
			kept = append(kept, w)
			digits += countDigits(w)
		}
	}
	if digits > maxMailDigits {
		kept = slices.DeleteFunc(kept, func(w string) bool { return countDigits(w) > 0 })
	}
	return workspaceName(strings.Join(kept, " "))
}

// countDigits is how many digits w has.
func countDigits(w string) int {
	n := 0
	for _, r := range w {
		if unicode.IsDigit(r) {
			n++
		}
	}
	return n
}
