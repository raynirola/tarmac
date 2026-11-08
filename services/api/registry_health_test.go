// Tests of how the platform notices the registry refusing its tokens: a transfer fails
// instead of copying the image whole, and /healthz says so.

package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestRegistryTokenError checks which failures count as the registry refusing a token
// (or none being made), which fail a transfer outright, and which don't.
func TestRegistryTokenError(t *testing.T) {
	for msg, refused := range map[string]bool{
		"unauthorized: authentication required":                    true,
		"denied: requested access to the resource is denied":       true,
		"Head \"http://127.0.0.1:5050/v2/x\": UNAUTHORIZED":        true,
		"dial tcp 127.0.0.1:5050: connect: connection refused":     false,
		"reading the daemon's progress: unexpected EOF":            false,
		"received unexpected HTTP status: 500 Internal Server Err": false,
	} {
		err := registryTokenError(errors.New(msg), false)
		if errors.Is(err, errRegistryTokens) != refused {
			t.Errorf("%q: %v, want refused=%v", msg, err, refused)
		}
	}
	if err := registryTokenError(errors.New("registry tokens aren't set up"), true); !errors.Is(err, errRegistryTokens) {
		t.Errorf("a token that can't be made: %v", err)
	}
	if registryTokenError(nil, true) != nil {
		t.Error("no error stays no error")
	}
}

// TestRegistryTokenStatus checks /healthz's check against a registry that takes the
// platform's tokens, one that refuses them, and none at all.
func TestRegistryTokenStatus(t *testing.T) {
	newTestSigner(t)
	refuse := false
	reg := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v2/" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || refuse {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
	}))
	t.Setenv("REGISTRY_URL", strings.TrimPrefix(reg.URL, "http://"))
	ctx := context.Background()
	if got := registryTokenStatus(ctx); got != "ok" {
		t.Errorf("tokens taken: %q", got)
	}
	refuse = true
	if got := registryTokenStatus(ctx); !strings.HasPrefix(got, "failing: the registry refuses") {
		t.Errorf("tokens refused: %q", got)
	}
	reg.Close()
	if got := registryTokenStatus(ctx); !strings.HasPrefix(got, "unreachable") {
		t.Errorf("no registry: %q", got)
	}
}
