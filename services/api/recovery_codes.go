// Recovery codes: ten single-use codes an account gets when it enrolls its first second
// factor, for when it has none of its factors to hand. They're shown once and stored as
// SHA-256 hashes (each has 80 random bits, so a hash can't be worked back). Making new
// ones replaces every old one. Using one is audited by its caller.

package main

import (
	"context"
	"crypto/rand"
	"strings"

	"github.com/jackc/pgx/v5"
)

// recoveryCodeCount is how many recovery codes an account gets at a time.
const recoveryCodeCount = 10

// recoveryAlphabet is what codes are written in: Crockford's base32 in lowercase, the
// digits and the letters but i, l, o and u, so each symbol is 5 bits and none is easily
// mistaken for another (recoveryCodeHash reads o as 0, and i and l as 1).
const recoveryAlphabet = "0123456789abcdefghjkmnpqrstvwxyz"

// newRecoveryCode is one code: 16 symbols (80 bits) in groups of four, xxxx-xxxx-xxxx-xxxx.
func newRecoveryCode() string {
	b := make([]byte, 16)
	rand.Read(b)
	var out strings.Builder
	for i, c := range b {
		if i > 0 && i%4 == 0 {
			out.WriteByte('-')
		}
		out.WriteByte(recoveryAlphabet[int(c)%len(recoveryAlphabet)])
	}
	return out.String()
}

// newRecoveryCodes is a fresh set of recoveryCodeCount codes.
func newRecoveryCodes() []string {
	codes := make([]string, recoveryCodeCount)
	for i := range codes {
		codes[i] = newRecoveryCode()
	}
	return codes
}

// recoveryCodeHash is the stored form of a code as someone typed it: lowercased, without
// spaces or dashes, with the letters people type for 0 and 1 read as those, hashed.
func recoveryCodeHash(code string) string {
	return hashSecret(strings.NewReplacer("o", "0", "i", "1", "l", "1").Replace(strings.ToLower(normalizeCode(code))))
}

// replaceRecoveryCodes gives user userID a new set of recovery codes, in db, retiring
// every old one, and returns them to show once.
func replaceRecoveryCodes(ctx context.Context, db querier, userID string) ([]string, error) {
	if _, err := db.Exec(ctx, `DELETE FROM recovery_codes WHERE user_id = $1`, userID); err != nil {
		return nil, err
	}
	codes := newRecoveryCodes()
	for _, c := range codes {
		if _, err := db.Exec(ctx, `INSERT INTO recovery_codes (user_id, code_hash) VALUES ($1, $2) ON CONFLICT DO NOTHING`,
			userID, recoveryCodeHash(c)); err != nil {
			return nil, err
		}
	}
	return codes, nil
}

// regenerateRecoveryCodes replaces user userID's recovery codes in one transaction.
func (s *server) regenerateRecoveryCodes(ctx context.Context, userID string) (codes []string, err error) {
	err = pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		codes, err = replaceRecoveryCodes(ctx, tx, userID)
		return err
	})
	return codes, err
}

// useRecoveryCode spends one of user userID's unused recovery codes, reporting whether
// code was one. Two requests racing with the same code can't both spend it.
func (s *server) useRecoveryCode(ctx context.Context, userID, code string) (bool, error) {
	tag, err := s.db.Exec(ctx, `UPDATE recovery_codes SET used_at = now() WHERE user_id = $1 AND code_hash = $2 AND used_at IS NULL`,
		userID, recoveryCodeHash(code))
	return err == nil && tag.RowsAffected() == 1, err
}

// recoveryCodesUnused reports whether every one of codes is an unused recovery code of
// user userID, without spending any.
func (s *server) recoveryCodesUnused(ctx context.Context, userID string, codes []string) (bool, error) {
	if len(codes) == 0 {
		return false, nil
	}
	hashes := make([]string, len(codes))
	for i, c := range codes {
		hashes[i] = recoveryCodeHash(c)
	}
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(DISTINCT code_hash) FROM recovery_codes WHERE user_id = $1 AND code_hash = ANY($2) AND used_at IS NULL`,
		userID, hashes).Scan(&n)
	return n == len(codes), err
}

// recoveryCodesLeft is how many unused recovery codes user userID has.
func (s *server) recoveryCodesLeft(ctx context.Context, userID string) (int, error) {
	var n int
	err := s.db.QueryRow(ctx, `SELECT count(*) FROM recovery_codes WHERE user_id = $1 AND used_at IS NULL`, userID).Scan(&n)
	return n, err
}
