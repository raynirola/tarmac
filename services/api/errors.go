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
// errNotFound as a 404, and anything else as a 500 with the error's text.
func writeErr(w http.ResponseWriter, err error) {
	var ae *apiError
	status, msg := http.StatusInternalServerError, err.Error()
	switch {
	case errors.As(err, &ae):
		status, msg = ae.status, ae.msg
	case errors.Is(err, errNotFound):
		status, msg = http.StatusNotFound, "not found"
	}
	writeJSON(w, status, map[string]string{"error": msg})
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
