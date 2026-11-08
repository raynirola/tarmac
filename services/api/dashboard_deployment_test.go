// Tests for splitting and showing deployment logs (dashboard_deployment.go).

package main

import (
	"strings"
	"testing"
)

// TestSplitDeployLog checks splitting a deployment's log into its build and deploy
// parts at the deploy marker.
func TestSplitDeployLog(t *testing.T) {
	log := "==> cloned repo\n==> building image\n#1 DONE\n==> deploying image tarmac/x:1\n==> starting app web (replica 1 of 1) with 3 variables\n"
	build, deploy := splitDeployLog(log)
	if !strings.HasSuffix(build, "#1 DONE\n") || !strings.HasPrefix(deploy, "==> deploying image ") {
		t.Fatalf("build %q, deploy %q", build, deploy)
	}
	if build, deploy = splitDeployLog("==> building image\n#3 running\n"); deploy != "" || !buildStarted.MatchString(build) {
		t.Fatalf("still building: %q / %q", build, deploy)
	}
}

// TestTerminalText checks that carriage returns overwrite a line as a terminal shows
// it, keeping only the last progress update.
func TestTerminalText(t *testing.T) {
	if got := terminalText("a\r\nbuilding 10%\rbuilding 100%\r\nc"); got != "a\nbuilding 100%\nc" {
		t.Fatalf("terminalText = %q", got)
	}
}
