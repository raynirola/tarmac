# Code style

How tarmac's Go code is organised and commented. It applies to every module
(`services/api`, `services/edge`, `cli`, `e2e`). A change that only tidies code
(moves, splits, renames, comments) must not change behaviour.

## Size

| What | Limit | Notes |
|---|---|---|
| A Go file | 500 lines (tests: 600) | Split by responsibility, not alphabetically. |
| A function or method | 60 lines, comments included | Route tables and other pure data may run longer only if splitting them by area isn't possible. |
| A string literal | about 20 lines | Templates, stylesheets and scripts live in their own files under `services/api/web/`, loaded with `//go:embed`. |

Name files `<area>_<topic>.go`, so the files of one area sort together:
`deploy_build.go`, `deploy_start.go`, `dashboard_service.go`. A file's tests sit
next to it as `<area>_<topic>_test.go`.

## Comments

**File header.** Every file opens with a block comment that says what the file
is responsible for and, where it helps, which files hold its neighbours. Leave
a blank line between it and the package clause, so it isn't taken for the
package's documentation:

```go
// Deployment builds: turning a source archive or repository into an image,
// with Railpack or the app's own Dockerfile, through a builder per workspace.
// Starting the built image is in deploy_start.go.

package main
```

**Package documentation** lives in the package's `doc.go` and nowhere else.

**Doc comments.** Every type, function, method, and package-level variable or
constant block has one. It starts with the identifier's name and says what it
does and what a caller relies on: what it returns, when it fails, whether it
blocks, what it changes. It does not narrate the body.

```go
// waitForNode waits until node n answers again, for up to max. Once a full wait
// has given up, later calls get one short try, so a long outage fails fast.
func waitForNode(ctx context.Context, n *node, max time.Duration) bool {
```

**Inside a function**, comment only what the code can't say: why a choice was
made, a platform quirk, an ordering that matters. Not what the next line does.

**Voice.** Plain present tense, written for the next person to read the code.
No "This function…", no ticket numbers, no TODO without the reason and what's
blocking it.

## Design

The SOLID principles, applied where they make the code easier to change:

- **Single responsibility.** One concern per file and per function. An HTTP
  handler parses the request, checks access, calls a domain function and
  writes the response; the domain function does the work, and can be called
  without HTTP.
- **Open/closed.** New runtimes and engines plug in through interfaces
  (`Runtime`; `engines.Engine` and its optional capabilities), not by adding
  cases to switches spread across files.
- **Liskov substitution.** An interface's implementations honour the whole
  contract its doc comment states (errors included), so callers never check
  which one they hold.
- **Interface segregation.** Interfaces are small and composed. A caller takes
  the narrowest one it needs.
- **Dependency inversion.** Code depends on interfaces at its boundaries (the
  runtime, the KMS, notification channels). Self-contained clients that don't
  need the server's state live in their own packages under
  `services/api/internal/`.

## Checks

Before a change lands: `gofmt -l .` prints nothing, and `go build ./...`,
`go vet ./...` and `go test ./...` pass in each module. For changes to the API,
`just e2e` also passes, against a running platform (`just dev`).
