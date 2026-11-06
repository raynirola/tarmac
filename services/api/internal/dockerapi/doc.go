// Package dockerapi speaks the Docker Engine API directly over a daemon's socket: no
// docker CLI process per call (~30ms each, plus a process per followed log), and a
// command's secrets go in the request body, never in any process's arguments or
// environment.
//
// A Client sends requests and decodes their answers; its errors tell a refused request
// (Error) from a failed connection (LinkError), which is worth waiting out, and a
// command that ran but exited non-zero (ExitError). The package knows nothing of nodes
// or the platform: which daemon a request goes to, and retrying over a dropped link, are
// the caller's.
package dockerapi
