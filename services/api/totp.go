// Authenticator-app codes (TOTP, RFC 6238): HMAC-SHA-1, six digits, 30-second steps,
// a step either side accepted for clock drift. A device's secret is 20 random bytes,
// shown as base32 and as an otpauth:// URI in a QR code (drawn here as inline SVG), and
// sealed at rest with the account's data key (crypto.go). Each device remembers the last
// step a code was used for, so a code (and any earlier one) works once. Storing devices
// is in second_factor.go.

package main

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"html/template"
	"net/url"
	"strings"
	"time"

	"rsc.io/qr"
)

// TOTP settings: the step, the digits in a code, the steps either side of now that are
// accepted, and the issuer apps show.
const (
	totpPeriod = 30 * time.Second
	totpDigits = 6
	totpSkew   = 1
	totpIssuer = "tarmac"
)

// totpEncoding is how secrets are written for people and apps: base32, no padding.
var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret is a fresh 20-byte secret (the size of an HMAC-SHA-1 key).
func newTOTPSecret() []byte {
	b := make([]byte, 20)
	rand.Read(b)
	return b
}

// totpStep is the 30-second step t falls in.
func totpStep(t time.Time) int64 { return t.Unix() / int64(totpPeriod/time.Second) }

// totpCode is the code for secret at step (RFC 4226's HOTP with the step as counter).
func totpCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	mac := hmac.New(sha1.New, secret)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[offset:offset+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, n%1_000_000)
}

// totpMatch finds the step code is for, within totpSkew steps of now, and later than
// lastStep (the last one used on this device). ok is false if there's none: a wrong,
// stale or reused code.
func totpMatch(secret []byte, code string, now time.Time, lastStep int64) (step int64, ok bool) {
	code = normalizeCode(code)
	if len(code) != totpDigits {
		return 0, false
	}
	current := totpStep(now)
	for s := current - totpSkew; s <= current+totpSkew; s++ {
		if s > lastStep && hmac.Equal([]byte(totpCode(secret, s)), []byte(code)) {
			return s, true
		}
	}
	return 0, false
}

// normalizeCode drops the spaces and dashes people type or paste into a code.
func normalizeCode(code string) string {
	return strings.Map(func(r rune) rune {
		if r == ' ' || r == '-' || r == '\t' {
			return -1
		}
		return r
	}, strings.TrimSpace(code))
}

// isTOTPCode reports whether code looks like an authenticator code (six digits) rather
// than a recovery code.
func isTOTPCode(code string) bool {
	code = normalizeCode(code)
	if len(code) != totpDigits {
		return false
	}
	return strings.Trim(code, "0123456789") == ""
}

// totpURI is the otpauth:// URI apps read: the issuer, the account's email as label,
// and the secret.
func totpURI(secret []byte, email string) string {
	q := url.Values{"secret": {totpEncoding.EncodeToString(secret)}, "issuer": {totpIssuer},
		"algorithm": {"SHA1"}, "digits": {"6"}, "period": {"30"}}
	return "otpauth://totp/" + url.PathEscape(totpIssuer+":"+email) + "?" + q.Encode()
}

// qrSVG draws text as a QR code, an inline SVG of dark modules on a light square with
// the standard four-module quiet zone. It's empty if text doesn't fit a QR code.
func qrSVG(text string) template.HTML {
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		return ""
	}
	const quiet = 4
	size := code.Size + 2*quiet
	var b strings.Builder
	fmt.Fprintf(&b, `<svg class="qr" xmlns="http://www.w3.org/2000/svg" viewBox="0 0 %d %d" width="%d" height="%d" shape-rendering="crispEdges" role="img" aria-label="QR code">`,
		size, size, size*4, size*4)
	fmt.Fprintf(&b, `<rect width="%d" height="%d" fill="#fff"/><path fill="#000" d="`, size, size)
	for y := 0; y < code.Size; y++ {
		for x := 0; x < code.Size; x++ {
			if code.Black(x, y) {
				fmt.Fprintf(&b, "M%d %dh1v1h-1z", x+quiet, y+quiet)
			}
		}
	}
	b.WriteString(`"/></svg>`)
	return template.HTML(b.String()) // only numbers and fixed markup: text never appears in it
}
