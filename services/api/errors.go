// JSON in and out of the API: decoding request bodies, writing responses, and errors
// that carry an HTTP status and a message safe to show users.

package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
)

// apiError is an error with an HTTP status and a message safe to show users.
type apiError struct {
	status int
	msg    string
}

// Error is the message shown to users.
func (e *apiError) Error() string { return e.msg }

// badRequestf is a 400 error with a formatted message.
func badRequestf(format string, args ...any) error {
	return &apiError{http.StatusBadRequest, fmt.Sprintf(format, args...)}
}

// notFoundf is a 404 error with a formatted message.
func notFoundf(format string, args ...any) error {
	return &apiError{http.StatusNotFound, fmt.Sprintf(format, args...)}
}

// conflictf is a 409 error with a formatted message.
func conflictf(format string, args ...any) error {
	return &apiError{http.StatusConflict, fmt.Sprintf(format, args...)}
}

// writeErr writes err as {"error": msg}: an apiError with its status and message,
// errNotFound as a 404, and anything else as a 500 with the plain platform message (the
// error itself goes to the server log under its reference).
func writeErr(w http.ResponseWriter, err error) {
	writeJSON(w, errStatus(err), map[string]string{"error": userMessage(err)})
}

// errStatus is the HTTP status err is shown with: an apiError's own, 404 for
// errNotFound, otherwise 500.
func errStatus(err error) int {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		return ae.status
	case errors.Is(err, errNotFound):
		return http.StatusNotFound
	}
	return http.StatusInternalServerError
}

// userMessage is err as a user may see it: an apiError's message (with any internal
// detail in it replaced), "not found" for errNotFound, and for anything else, which is
// unexpected and may name tarmac's own machinery, the plain platform message.
func userMessage(err error) string {
	var ae *apiError
	switch {
	case errors.As(err, &ae):
		return publicMessage(ae.msg)
	case errors.Is(err, errNotFound):
		return "not found"
	}
	return platformFault(err.Error())
}

// writeJSON writes v as a JSON response with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// decodeJSON reads a JSON request body into v; a malformed body is a 400 error.
func decodeJSON(r *http.Request, v any) error {
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		return badRequestf("invalid JSON: %v", err)
	}
	return nil
}
