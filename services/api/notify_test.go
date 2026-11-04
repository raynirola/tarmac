package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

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

func TestResetToken(t *testing.T) {
	for _, in := range []string{"neor_abc", "http://localhost:8080/reset/neor_abc", " neor_abc\n"} {
		if got := resetToken(in); got != "neor_abc" {
			t.Errorf("resetToken(%q) = %q", in, got)
		}
	}
}
