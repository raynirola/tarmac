// The errors a Client returns: the daemon refusing a request, the connection to it
// failing, and a command exiting non-zero. Their texts are the docker CLI's, which
// callers match on.

package dockerapi

import (
	"errors"
	"fmt"
	"net"
)

// Error is the daemon refusing a request. Its text is the CLI's, which callers match on.
type Error struct {
	Status  int
	Message string
}

// Error reads "Error response from daemon: " and the daemon's message.
func (e *Error) Error() string { return "Error response from daemon: " + e.Message }

// IsStatus says err is the daemon refusing a request with that HTTP status.
func IsStatus(err error, status int) bool {
	var e *Error
	return errors.As(err, &e) && e.Status == status
}

// LinkError is the connection to a daemon failing, not the request: worth waiting out.
type LinkError struct{ Err error }

// Error reads "error during connect: " and the cause, as the CLI says it.
func (e *LinkError) Error() string { return "error during connect: " + e.Err.Error() }

// Unwrap is the connection's own error.
func (e *LinkError) Unwrap() error { return e.Err }

// IsLinkError says err is (or wraps) a LinkError.
func IsLinkError(err error) bool {
	var l *LinkError
	return errors.As(err, &l)
}

// ExitError is a command that ran and exited non-zero.
type ExitError struct{ Code int }

// Error reads "exit status N", as os/exec says it.
func (e *ExitError) Error() string { return fmt.Sprintf("exit status %d", e.Code) }

// ExitCode is the command's exit status.
func (e *ExitError) ExitCode() int { return e.Code }

// isConnReset says err is a network operation failing mid-answer (a reset, a closed
// connection): the link, not the request.
func isConnReset(err error) bool {
	var op *net.OpError
	return errors.As(err, &op)
}
