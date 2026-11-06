// The package documentation of the tarmac CLI. The entry point is in main.go.

// Command tarmac is the tarmac CLI: it deploys folders and images, and manages
// projects, environments, services, variables, databases and the workspace,
// all through the platform's HTTP API (TARMAC_API_URL, default
// http://localhost:8080). `tarmac help` lists its commands; usage.txt holds
// that text.
//
// Each top-level command is a func([]string) error in the commands table in
// main.go. A command with several verbs (tarmac db, tarmac env, ...) parses
// its flags once, then runs one function per verb from its own table: a map
// by name, or an ordered list of verbs (see verb in verbs.go).
package main
