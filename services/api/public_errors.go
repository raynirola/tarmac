// What users see when something fails on the platform's side: a deploy that couldn't
// reach a node, a database that couldn't start because a node's Docker didn't answer.
// The raw error names nodes, sockets and paths on the servers running tarmac, which
// mean nothing to the user and shouldn't reach them. They get a plain message with a
// reference instead; the full error goes to the server log under that reference, for
// the operators. Failures caused by the app itself (a build error, a crash, no answer on
// $PORT) are left as they are: those are the user's to fix.

package main

import (
	"crypto/rand"
	"encoding/hex"
	"log/slog"
	"os"
	"regexp"
	"strings"
)

// internalMarkers are pieces of text only an error from tarmac's own machinery has.
var internalMarkers = []string{
	"dial unix", "error during connect", ".sock:", ".sock ", "http://docker/", "Cannot connect to the Docker daemon",
	"has been unreachable for", "/var/nodes/", "the tunnel", "ssh: ", "node node-", "KMS: ", "Error response from daemon",
}

// platformHome is the home directory of the account running the API, whose paths
// (e.g. /Users/ray/...) never belong in a user-facing message.
var platformHome, _ = os.UserHomeDir()

// looksInternal reports whether msg comes from tarmac's own machinery rather than the
// user's app.
func looksInternal(msg string) bool {
	if platformHome != "" && len(platformHome) > 1 && strings.Contains(msg, platformHome+"/") {
		return true
	}
	for _, m := range internalMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// platformFaultText is what a user sees for a platform-side failure; ref, if any, finds
// the full error in the server log.
func platformFaultText(ref string) string {
	msg := "tarmac had a problem on its side, not in your app, and couldn't finish this. Anything already running keeps running. Try again in a few minutes"
	if ref != "" {
		return msg + "; if it keeps happening, mention reference " + ref + "."
	}
	return msg + "."
}

// publicMessage is msg as a user may see it: unchanged if it's about their app, else
// the plain platform message, with the original logged under a new reference.
func publicMessage(msg string) string {
	if !looksInternal(msg) {
		return msg
	}
	return platformFault(msg)
}

// platformFault logs msg, a platform-side failure, under a new reference and returns
// the plain message that names it.
func platformFault(msg string) string {
	b := make([]byte, 4)
	rand.Read(b)
	ref := "ref-" + hex.EncodeToString(b)
	slog.Error("platform fault shown to a user as "+ref, "ref", ref, "err", msg)
	return platformFaultText(ref)
}

// publicError is a failure as a user may see it: a platform failure (isInfra, or
// internal detail in its text) becomes the plain message, logged under a reference.
func publicError(err error) string {
	if err == nil {
		return ""
	}
	if isInfra(err) {
		return platformFault(err.Error())
	}
	return publicMessage(err.Error())
}

// faultRefPattern finds the reference platformFault puts in a message.
var faultRefPattern = regexp.MustCompile(`\bref-[0-9a-f]{8}\b`)

// errorRef is the reference in a platform-fault message, or "".
func errorRef(msg string) string { return faultRefPattern.FindString(msg) }

// faultSummary is a failure message as an alert shows it: the reference taken out (the
// alert shows it on its own), and the platform's own message shortened.
func faultSummary(msg string) string {
	if strings.HasPrefix(msg, "tarmac had a problem on its side") {
		return "Something went wrong on tarmac's side, not in your app. Try again in a few minutes."
	}
	return strings.TrimSpace(msg)
}

// redactStored hides internal detail in an error recorded before messages were made
// public at write time. It logs nothing: the original is already in the server log.
func redactStored(msg string) string {
	if !looksInternal(msg) {
		return msg
	}
	return platformFaultText("")
}

// redactLog hides internal detail in a deployment's log as it's shown: a line that
// carries some is replaced with the plain message, keeping its "==> " step marker.
func redactLog(log string) string {
	if !looksInternal(log) {
		return log
	}
	lines := strings.Split(log, "\n")
	for i, l := range lines {
		if looksInternal(l) {
			prefix := ""
			if strings.HasPrefix(l, "==> ") {
				prefix = "==> "
				if strings.HasPrefix(l, "==> deploy failed") {
					prefix = "==> deploy failed: "
				}
			}
			lines[i] = prefix + platformFaultText("")
		}
	}
	return strings.Join(lines, "\n")
}
