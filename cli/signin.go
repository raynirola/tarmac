// Signing in with a second factor. A right password (or GitHub) gets a challenge from the
// API, not a token: tarmac asks for a code from the account's authenticator app (or a
// recovery code) and trades the challenge and code for the token. An account with no
// second factor yet sets up an authenticator app right here, or in the browser, once
// it showed it has its address: with the code emailed to it, or, for an address not
// confirmed yet, the confirmation link (proveAddress). Accounts that only have passkeys
// sign in with tarmac login --browser: the dashboard approves the CLI's request, after
// a recent sign-in there, and the CLI picks up its token. Operators who signed in
// recently can reset an account's second factors (tarmac operator reset-2fa).

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"
)

// signInStep is the API's answer to a first factor: the challenge to finish with, and
// how; or, for an account with no second factor yet, enrollment_required, where to set
// one up in the browser, and whether a code was emailed to prove the address with or
// the address has to be confirmed first.
type signInStep struct {
	Error              string   `json:"error"`
	Challenge          string   `json:"challenge"`
	Methods            []string `json:"methods"`
	EnrollmentRequired bool     `json:"enrollment_required"`
	EnrollURL          string   `json:"enroll_url"`
	EmailCodeSent      bool     `json:"email_code_sent"`
	EmailUnconfirmed   bool     `json:"email_unconfirmed"`
}

// codeTries is how many times tarmac asks for a code before giving up.
const codeTries = 3

// cliTokenName is what this machine's sign-in token is called.
func cliTokenName() string {
	host, _ := os.Hostname()
	return "tarmac CLI on " + host
}

// signIn posts body to a first-factor endpoint (signup or login) and finishes the
// sign-in it starts.
func signIn(path string, body any) error {
	b, err := json.Marshal(body)
	if err != nil {
		return err
	}
	resp, err := http.Post(apiURL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		return unreachable(err)
	}
	return finishSignIn(resp)
}

// finishSignIn takes the API's answer to a first factor: a challenge (asking for a
// code, or setting up an authenticator app first), or a token, which it saves.
func finishSignIn(resp *http.Response) error {
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	var step signInStep
	json.Unmarshal(b, &step)
	switch {
	case step.Challenge != "" && step.EnrollmentRequired:
		return enrollTOTP(step)
	case step.Challenge != "" && resp.StatusCode < 300:
		return secondFactor(step)
	}
	resp.Body = io.NopCloser(bytes.NewReader(b))
	var auth authResponse
	if err := decode(resp, &auth); err != nil {
		return err
	}
	return saveLogin(auth)
}

// secondFactor asks for a code (an authenticator's, or a recovery code) and finishes
// the sign-in with it, asking again after a wrong one.
func secondFactor(step signInStep) error {
	if !slices.Contains(step.Methods, "totp") && !slices.Contains(step.Methods, "recovery") {
		return errors.New("this account signs in with a passkey: run tarmac login --browser")
	}
	prompt := "Code from your authenticator app (or a recovery code): "
	if !slices.Contains(step.Methods, "totp") {
		prompt = "Recovery code (or run tarmac login --browser to use a passkey): "
	}
	var auth authResponse
	err := askCode(prompt, func(code string) (int, error) {
		return postStatus("/v1/auth/login/second-factor", map[string]string{"challenge": step.Challenge, "code": code,
			"token_name": cliTokenName()}, &auth)
	})
	if err != nil {
		return err
	}
	return saveLogin(auth)
}

// enrollTOTP sets up an authenticator app for an account with no second factor yet,
// once it proved its address (proveAddress), finishing its sign-in, and shows its
// recovery codes once.
func enrollTOTP(step signInStep) error {
	fmt.Printf("Your account needs two-factor authentication. Set up an authenticator app now\n(or in the browser instead: %s).\n", step.EnrollURL)
	if err := proveAddress(step); err != nil {
		return err
	}
	var setup struct{ Device, Secret, URI string }
	if err := sendJSON(http.MethodPost, "/v1/auth/login/enroll", map[string]string{"challenge": step.Challenge, "name": "Authenticator app"}, &setup); err != nil {
		return err
	}
	fmt.Printf("\nAdd this key to your authenticator app (1Password, Google Authenticator, Authy...):\n\n    %s\n\nor open this link where the app is:\n\n    %s\n\n", groupKey(setup.Secret), setup.URI)
	var done struct {
		authResponse
		RecoveryCodes []string `json:"recovery_codes"`
	}
	err := askCode("Code the app shows: ", func(code string) (int, error) {
		return postStatus("/v1/auth/login/enroll/confirm", map[string]string{"challenge": step.Challenge, "device": setup.Device,
			"code": code, "token_name": cliTokenName()}, &done)
	})
	if err != nil {
		return err
	}
	fmt.Println("\nTwo-factor authentication is on. Save these recovery codes somewhere safe; each signs you in once\nif you lose the app, and they aren't shown again:")
	fmt.Println()
	for _, c := range done.RecoveryCodes {
		fmt.Println("    " + c)
	}
	fmt.Println()
	return saveLogin(done.authResponse)
}

// proveAddress shows that an account with no second factor yet has its address, before
// it enrolls one: with the code just emailed there, or, if the address isn't confirmed
// yet, with the confirmation link sent to it. An empty answer sends a new code (or
// link); a wrong code is asked for again, up to codeTries.
func proveAddress(step signInStep) error {
	prompt, path, field := "Code we emailed you (Enter sends a new one): ", "/v1/auth/login/enroll/email", "code"
	switch {
	case step.EmailUnconfirmed:
		fmt.Println("First confirm your email: open the link we sent to your address, or paste it here.")
		prompt, path, field = "Confirmation link (Enter sends a new one): ", "/v1/auth/verify", "token"
	case step.EmailCodeSent:
		fmt.Println("First, to show the account is yours, enter the code we just emailed you.")
	}
	for tries := 1; ; {
		fmt.Fprint(os.Stderr, prompt)
		answer, err := readLine()
		if err != nil {
			return err
		}
		if answer = strings.TrimSpace(answer); answer == "" {
			if err := sendJSON(http.MethodPost, "/v1/auth/login/enroll/email/send", map[string]string{"challenge": step.Challenge}, nil); err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "Sent. Check your inbox.")
			continue
		}
		status, err := postStatus(path, map[string]string{"challenge": step.Challenge, field: answer}, nil)
		if err == nil || status != http.StatusUnauthorized || tries == codeTries {
			return err
		}
		fmt.Fprintln(os.Stderr, err)
		tries++
	}
}

// askCode prompts for a code and tries it with try, asking again (up to codeTries)
// while the API answers 401, a wrong code.
func askCode(prompt string, try func(code string) (int, error)) error {
	for i := 1; ; i++ {
		fmt.Fprint(os.Stderr, prompt)
		code, err := readLine()
		if err != nil {
			return err
		}
		status, err := try(strings.TrimSpace(code))
		if err == nil || status != http.StatusUnauthorized || i == codeTries {
			return err
		}
		fmt.Fprintln(os.Stderr, err)
	}
}

// postStatus posts body as JSON to path and decodes the answer into out, returning the
// HTTP status with any error.
func postStatus(path string, body, out any) (int, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return 0, err
	}
	resp, err := http.Post(apiURL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		return 0, unreachable(err)
	}
	return resp.StatusCode, decode(resp, out)
}

// groupKey writes an authenticator key in groups of four, as apps that take it typed
// show it.
func groupKey(key string) string {
	var groups []string
	for len(key) > 4 {
		groups = append(groups, key[:4])
		key = key[4:]
	}
	return strings.Join(append(groups, key), " ")
}

// pollSignIn polls path with body every interval seconds until deadline, while the API
// answers 202, printing a dot each time, and returns its first other answer.
func pollSignIn(path string, body map[string]string, interval int, deadline time.Time) (*http.Response, error) {
	b, _ := json.Marshal(body)
	for time.Now().Before(deadline) {
		time.Sleep(time.Duration(max(interval, 2)) * time.Second)
		resp, err := http.Post(apiURL+path, "application/json", bytes.NewReader(b))
		if err != nil {
			return nil, unreachable(err)
		}
		if resp.StatusCode != http.StatusAccepted {
			fmt.Println()
			return resp, nil
		}
		resp.Body.Close()
		fmt.Print(".")
	}
	fmt.Println()
	return nil, errors.New("that took too long; run tarmac login again")
}

// browserLogin signs in by approving this machine's request in the dashboard, where
// the account is signed in with both factors (or a passkey).
func browserLogin() error {
	var start struct {
		Handle          string `json:"handle"`
		UserCode        string `json:"user_code"`
		VerificationURI string `json:"verification_uri"`
		ExpiresIn       int    `json:"expires_in"`
		Interval        int    `json:"interval"`
	}
	if err := sendJSON(http.MethodPost, "/v1/auth/cli", nil, &start); err != nil {
		return err
	}
	fmt.Printf("Open %s, sign in, and type this code there:\n\n    %s\n\nWaiting for approval...", start.VerificationURI, start.UserCode)
	resp, err := pollSignIn("/v1/auth/cli/poll", map[string]string{"handle": start.Handle, "token_name": cliTokenName()},
		start.Interval, time.Now().Add(time.Duration(start.ExpiresIn)*time.Second))
	if err != nil {
		return err
	}
	return finishSignIn(resp)
}

// operatorCmd runs the platform operators' account commands: reset-2fa removes every
// second factor and recovery code of an account that lost them all, after the operator
// confirms; its owner sets up a new one at their next sign-in.
func operatorCmd(args []string) error {
	flags := flag.NewFlagSet("operator", flag.ExitOnError)
	yes := flags.Bool("yes", false, "don't ask for confirmation")
	pos := parseFlags(flags, args)
	if len(pos) != 2 || pos[0] != "reset-2fa" {
		return errors.New("usage: tarmac operator reset-2fa <email> [--yes]")
	}
	email := strings.ToLower(strings.TrimSpace(pos[1]))
	if err := confirm("This removes every authenticator app, passkey and recovery code of "+email+
		" and signs it out everywhere. Only do this once you're sure the request comes from its owner.", email, *yes); err != nil {
		return err
	}
	var out struct{ Status string }
	if err := sendJSON(http.MethodPost, "/v1/operator/reset-2fa", map[string]string{"email": email}, &out); err != nil {
		return err
	}
	fmt.Println(out.Status)
	return nil
}
