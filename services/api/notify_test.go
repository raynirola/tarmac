// Tests of notifications (webhook safety, masking and message bodies) and of reading
// password reset links.

package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWebhooksRefusePrivateAddresses checks that webhooks can't reach a private address
// unless WEBHOOK_ALLOW_PRIVATE is set.
func TestWebhooksRefusePrivateAddresses(t *testing.T) {
	t.Setenv("WEBHOOK_ALLOW_PRIVATE", "")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer srv.Close()
	s := &server{}
	status, msg := s.post(context.Background(), "webhook", srv.URL, "secret", "test", 1, []byte(`{}`))
	if status != 0 || !strings.Contains(msg, "private address") {
		t.Fatalf("posting to %s: got %d %q, want a refusal", srv.URL, status, msg)
	}

	t.Setenv("WEBHOOK_ALLOW_PRIVATE", "true")
	if status, msg := s.post(context.Background(), "webhook", srv.URL, "secret", "test", 1, []byte(`{}`)); status != 200 {
		t.Fatalf("with WEBHOOK_ALLOW_PRIVATE: got %d %q", status, msg)
	}
}

// TestMaskURLHidesSlackCredential checks that listed URLs keep only their host.
func TestMaskURLHidesSlackCredential(t *testing.T) {
	for in, want := range map[string]string{
		"https://hooks.slack.com/services/T0/B0/xyz": "https://hooks.slack.com/…",
		"https://example.com":                        "https://example.com",
	} {
		if got := maskURL(in); got != want {
			t.Errorf("maskURL(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestWebhookBody checks the Slack message and the generic JSON body of an event.
func TestWebhookBody(t *testing.T) {
	ev := event{Name: "deploy.failed", Text: "shop/production/web: deploy d1 failed", URL: "http://localhost:8080/deployments/d1"}
	var slack map[string]string
	json.Unmarshal(webhookBody("slack", ev), &slack)
	if want := ":red_circle: shop/production/web: deploy d1 failed <http://localhost:8080/deployments/d1|View>"; slack["text"] != want {
		t.Errorf("slack text = %q, want %q", slack["text"], want)
	}
	var generic map[string]any
	json.Unmarshal(webhookBody("webhook", ev), &generic)
	if generic["event"] != "deploy.failed" || generic["url"] != ev.URL {
		t.Errorf("webhook body = %v", generic)
	}
}

// TestResetToken checks that a reset token is found in a token or a whole link.
func TestResetToken(t *testing.T) {
	for _, in := range []string{"tmr_abc", "http://localhost:8080/reset/tmr_abc", " tmr_abc\n"} {
		if got := resetToken(in); got != "tmr_abc" {
			t.Errorf("resetToken(%q) = %q", in, got)
		}
	}
}
