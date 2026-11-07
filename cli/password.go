// tarmac password: asking for a password reset link, and choosing a new
// password with one. Signing in is in account.go.

package main

import (
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

	"golang.org/x/term"
)

// passwordCmd asks for a reset link, or uses one.
func passwordCmd(args []string) error {
	flags := flag.NewFlagSet("password", flag.ExitOnError)
	email := flags.String("email", "", "your email")
	pos := parseFlags(flags, args)
	switch {
	case len(pos) == 1 && pos[0] == "forgot":
		if *email == "" {
			*email = loadCredentials().Email
		}
		if *email == "" {
			fmt.Fprint(os.Stderr, "Email: ")
			line, _ := readLine()
			*email = strings.TrimSpace(line)
		}
		if err := sendJSON(http.MethodPost, "/v1/auth/password/forgot", map[string]string{"email": *email}, nil); err != nil {
			return err
		}
		fmt.Printf("If %s has an account, a reset link is on its way (it works for an hour).\nThen: tarmac password reset <link>\n", *email)
		return nil
	case len(pos) == 2 && pos[0] == "reset":
		password, err := readPassword("New password: ")
		if err != nil {
			return err
		}
		if term.IsTerminal(int(os.Stdin.Fd())) {
			again, err := readPassword("Again: ")
			if err != nil {
				return err
			}
			if again != password {
				return errors.New("the passwords don't match")
			}
		}
		if err := sendJSON(http.MethodPost, "/v1/auth/password/reset", map[string]string{"token": pos[1], "password": password}, nil); err != nil {
			return err
		}
		fmt.Println("Password changed. You're signed out everywhere and your API tokens are revoked; sign in again with tarmac login.")
		return nil
	}
	return errors.New("usage: tarmac password forgot [--email e] | tarmac password reset <link>")
}
