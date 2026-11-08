// The seed's accounts, made straight in the database with the API's own store
// functions: each with a confirmed email, a password, an authenticator app and recovery
// codes, written to var/seed-accounts.env, and a short-lived API token the seed acts
// with over HTTP and deletes when it's done. Credentials already on file are kept, so
// running the seed again signs in the same way.

package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// seedCreds are an account's sign-in details: its password, its authenticator app's
// secret (base32, as apps take it) and its recovery codes.
type seedCreds struct {
	Password, TOTPSecret string
	RecoveryCodes        []string
}

// seededAccount is a demo account once it's in the database: its credentials, its user
// and the seed's token for it (TokenID to delete it).
type seededAccount struct {
	seedAccount
	seedCreds
	User           User
	Token, TokenID string
}

// seedTokenLifetime is how long a seed token works, should the seed die before deleting it.
const seedTokenLifetime = 2 * time.Hour

// Where the credentials go: every seeded account's, and the UX test account's own file
// (read by the UX checks), both under DATA_DIR.
const (
	seedAccountsFile = "seed-accounts.env"
	uxTestFile       = "ux-test-account.env"
)

// ensureSeedAccounts makes or updates every account in seedAccounts, keeping the
// credentials known from known (by account key), and mints each a seed token.
func (s *server) ensureSeedAccounts(ctx context.Context, known map[string]seedCreds) ([]seededAccount, error) {
	var out []seededAccount
	for _, a := range seedAccounts {
		acc, err := s.ensureSeedAccount(ctx, a, known[a.Key])
		if err != nil {
			return out, fmt.Errorf("%s: %w", a.Email, err)
		}
		out = append(out, acc)
	}
	return out, nil
}

// ensureSeedAccount makes account a, or brings an existing one in line: password, flags,
// authenticator app and recovery codes, keeping what creds already knows. Then it mints
// the account's seed token.
func (s *server) ensureSeedAccount(ctx context.Context, a seedAccount, creds seedCreds) (seededAccount, error) {
	acc := seededAccount{seedAccount: a, seedCreds: creds}
	if acc.Password == "" {
		acc.Password = newSeedPassword()
	}
	if err := s.ensureSeedUser(ctx, &acc); err != nil {
		return acc, err
	}
	codes, err := s.ensureSeedTOTP(ctx, &acc)
	if err != nil {
		return acc, fmt.Errorf("authenticator app: %w", err)
	}
	if err := s.ensureSeedRecoveryCodes(ctx, &acc, codes); err != nil {
		return acc, fmt.Errorf("recovery codes: %w", err)
	}
	now := time.Now()
	acc.TokenID, acc.Token, err = s.createAPIToken(ctx, acc.User, "seed (deleted when the seed finishes)",
		tokenGrant{Scope: scopeFull, Expires: now.Add(seedTokenLifetime), VerifiedAt: &now})
	return acc, err
}

// ensureSeedUser makes the account, or sets an existing one's password to acc's (the
// same one when it was known), then confirms its email, lets it create workspaces and,
// for an operator, makes it one. It leaves acc.User as stored.
func (s *server) ensureSeedUser(ctx context.Context, acc *seededAccount) error {
	u, err := s.userByEmail(ctx, acc.Email)
	switch {
	case errors.Is(err, errNotFound):
		_, err = s.createUser(ctx, newAccount{Email: acc.Email, Name: acc.Name, Password: acc.Password, Verified: true, CreatesWorkspaces: true})
	case err == nil:
		var hash string
		if hash, err = hashPassword(ctx, acc.Password); err == nil {
			err = setPassword(ctx, s.db, u, hash)
		}
	}
	if err != nil {
		return err
	}
	if _, err := s.db.Exec(ctx, `UPDATE users SET email_verified = true, creates_workspaces = true, operator = operator OR $2 WHERE email = $1`,
		acc.Email, acc.Operator); err != nil {
		return err
	}
	acc.User, err = s.userByEmail(ctx, acc.Email)
	return err
}

// ensureSeedTOTP makes sure the account has a confirmed authenticator app with acc's
// secret, enrolling one (with a new secret, if none was known) when it hasn't. It
// returns the recovery codes made if that was the account's first enrollment.
func (s *server) ensureSeedTOTP(ctx context.Context, acc *seededAccount) ([]string, error) {
	var secret []byte
	if acc.TOTPSecret != "" {
		var err error
		if secret, err = totpEncoding.DecodeString(strings.ToUpper(strings.ReplaceAll(acc.TOTPSecret, " ", ""))); err != nil {
			return nil, fmt.Errorf("the TOTP secret on file isn't base32: %w", err)
		}
		if has, err := s.hasTOTPSecret(ctx, acc.User.ID, secret); err != nil || has {
			return nil, err
		}
	} else {
		secret = newTOTPSecret()
	}
	id, err := s.addTOTPDevice(ctx, acc.User, "Seed authenticator", secret)
	if err != nil {
		return nil, err
	}
	codes, err := s.confirmTOTP(ctx, acc.User, id, totpCode(secret, totpStep(time.Now())), nil)
	acc.TOTPSecret = totpEncoding.EncodeToString(secret)
	return codes, err
}

// ensureSeedRecoveryCodes settles the account's recovery codes: fresh ones from its
// first enrollment, else the ones on file while they're all unused, else a new set.
func (s *server) ensureSeedRecoveryCodes(ctx context.Context, acc *seededAccount, fresh []string) error {
	if len(fresh) > 0 {
		acc.RecoveryCodes = fresh
		return nil
	}
	ok, err := s.recoveryCodesUnused(ctx, acc.User.ID, acc.RecoveryCodes)
	if err != nil || ok {
		return err
	}
	acc.RecoveryCodes, err = s.regenerateRecoveryCodes(ctx, acc.User.ID)
	return err
}

// deleteSeedTokens deletes the seed's tokens.
func (s *server) deleteSeedTokens(ctx context.Context, accounts []seededAccount) {
	for _, a := range accounts {
		if a.TokenID != "" {
			if err := s.revokeToken(ctx, a.User.ID, a.TokenID); err != nil {
				fmt.Fprintf(os.Stderr, "seed: couldn't delete %s's seed token %s: %v\n", a.Email, a.TokenID, err)
			}
		}
	}
}

// newSeedPassword is a random 20-character password of letters and digits.
func newSeedPassword() string {
	const alphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 20)
	rand.Read(b)
	for i := range b {
		b[i] = alphabet[int(b[i])%len(alphabet)]
	}
	return string(b)
}

// loadSeedCreds reads the credentials already on file, by account key: the seed's own
// file, then the UX test account's, which wins for uxtest. Missing files are empty.
func loadSeedCreds(dir string) (map[string]seedCreds, error) {
	creds := map[string]seedCreds{}
	all, err := readEnvFile(filepath.Join(dir, seedAccountsFile))
	if err != nil {
		return nil, err
	}
	for _, a := range seedAccounts {
		p := strings.ToUpper(a.Key) + "_"
		creds[a.Key] = credsFrom(all[p+"PASSWORD"], all[p+"TOTP_SECRET"], all[p+"RECOVERY_CODES"])
	}
	ux, err := readEnvFile(filepath.Join(dir, uxTestFile))
	if err != nil {
		return nil, err
	}
	if ux["password"] != "" {
		creds["uxtest"] = credsFrom(ux["password"], ux["totp_secret"], ux["recovery_codes"])
	}
	return creds, nil
}

// credsFrom is credentials from their file values; codes are space-separated.
func credsFrom(password, secret, codes string) seedCreds {
	return seedCreds{Password: password, TOTPSecret: secret, RecoveryCodes: strings.Fields(codes)}
}

// readEnvFile reads KEY=value lines, skipping blanks and comments and unquoting values.
// A missing file is empty.
func readEnvFile(path string) (map[string]string, error) {
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return parseEnv(f), nil
}

// parseEnv parses KEY=value lines (see readEnvFile).
func parseEnv(r io.Reader) map[string]string {
	vals := map[string]string{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		k, v, ok := strings.Cut(line, "=")
		if !ok || line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		vals[strings.TrimSpace(k)] = v
	}
	return vals
}

// seedAccountsEnv is the credentials file's content for accounts, signing in at
// dashboard.
func seedAccountsEnv(accounts []seededAccount, dashboard string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Demo accounts made by `tarmac-api seed` (just seed). Sign in at %s\n", dashboard)
	b.WriteString("# with the email and password, then a code from the TOTP secret (e.g. oathtool --totp -b SECRET)\n# or one of the recovery codes.\n")
	for _, a := range accounts {
		p := strings.ToUpper(a.Key) + "_"
		fmt.Fprintf(&b, "\n%sEMAIL=%s\n%sPASSWORD=%s\n%sTOTP_SECRET=%s\n%sRECOVERY_CODES=\"%s\"\n",
			p, a.Email, p, a.Password, p, a.TOTPSecret, p, strings.Join(a.RecoveryCodes, " "))
		if a.Operator {
			fmt.Fprintf(&b, "%sOPERATOR=true\n", p)
		}
	}
	return b.String()
}

// uxTestEnv is the UX test account's file, in the format the UX checks read.
func uxTestEnv(a seededAccount) string {
	return fmt.Sprintf("email=%s\npassword=%s\ntotp_secret=%s\nrecovery_codes=\"%s\"\n",
		a.Email, a.Password, a.TOTPSecret, strings.Join(a.RecoveryCodes, " "))
}

// writeSeedCreds writes the credentials files, readable only by their owner.
func writeSeedCreds(dir string, accounts []seededAccount, dashboard string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, seedAccountsFile)
	if err := writeOwnerOnly(path, seedAccountsEnv(accounts, dashboard)); err != nil {
		return "", err
	}
	if i := slices.IndexFunc(accounts, func(a seededAccount) bool { return a.Key == "uxtest" }); i >= 0 {
		if err := writeOwnerOnly(filepath.Join(dir, uxTestFile), uxTestEnv(accounts[i])); err != nil {
			return "", err
		}
	}
	return path, nil
}

// writeOwnerOnly writes content to path with mode 0600, tightening an existing file's.
func writeOwnerOnly(path, content string) error {
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// seedAccountByKey finds a seeded account by its key.
func seedAccountByKey(accounts []seededAccount, key string) (seededAccount, bool) {
	i := slices.IndexFunc(accounts, func(a seededAccount) bool { return a.Key == key })
	if i < 0 {
		return seededAccount{}, false
	}
	return accounts[i], true
}
