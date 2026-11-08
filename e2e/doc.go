// The package documentation of the end-to-end suite. The harness is in
// harness_test.go, the parts of the run in platform_test.go and postgres_test.go.

// Package e2e is tarmac's end-to-end suite: it drives a running platform the way people
// do (the CLI, the API, apps through the edge router) and checks what comes out. It
// deploys from an image and from source, provisions every engine, backs up, restores,
// rotates passwords, fills volumes, scales, and watches the process list for secrets.
//
// It creates a project of its own (e2e-<random>) and deletes it at the end. Run it
// against a dev platform (just dev), never one with real users:
//
//	just e2e                       # or: cd e2e && go test -tags e2e -count=1 -timeout 40m -v
//	E2E_KEEP=1 just e2e            # keep the project for a look afterwards
//	E2E_ONLY=deploy,volumes just e2e   # some parts: deploy, source, databases, postgres, volumes, scaling
//	E2E_CHAOS=1 just e2e           # also drop the tunnel to the nodes every 2 minutes
//
// It reads TARMAC_API_URL (default http://localhost:8080) and signs in like the CLI
// (TARMAC_TOKEN, else ~/.config/tarmac/credentials.json), or, with E2E_EMAIL and
// E2E_PASSWORD, signs in itself through the API with a code from E2E_TOTP_SECRET (an
// account without a second factor enrolls one, after the code emailed to it, or its
// confirmation link, read from Mailpit at E2E_MAILPIT, default http://localhost:8025;
// the run logs the new key). Apps are reached through the edge at E2E_EDGE (default
// 127.0.0.1:80). The secrets check samples this machine's
// process list, so it only runs when the API is on this machine. The volume.full
// notification goes to a webhook on this machine, which the platform reaches only with
// WEBHOOK_ALLOW_PRIVATE=true in its .env; without it, the volumes part checks the usage
// and skips the notification.
//
// The files have the e2e build tag, so go test ./... elsewhere never runs them.
package e2e
