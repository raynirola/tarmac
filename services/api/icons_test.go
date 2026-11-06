// Tests for recognising an app's runtime for its icon (icons.go).

package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestRuntimeFromInfo checks which runtime icon Railpack's build info selects for an
// app.
func TestRuntimeFromInfo(t *testing.T) {
	for _, c := range []struct{ info, want string }{
		{`{"detectedProviders":["node"],"metadata":{"nodeRuntime":"next","providers":"node"}}`, "next"},
		{`{"detectedProviders":["node"],"metadata":{"nodeRuntime":"node","providers":"node"}}`, "node"},
		{`{"detectedProviders":["python"],"metadata":{"pythonRuntime":"flask","providers":"python"}}`, "flask"},
		{`{"detectedProviders":["python"],"metadata":{"pythonRuntime":"uvloop","providers":"python"}}`, "python"}, // no icon: the language's
		{`{"detectedProviders":["golang"],"metadata":{}}`, "go"},
		{`{"detectedProviders":["staticfile"],"metadata":{}}`, "static"},
		{`{"detectedProviders":[],"metadata":{}}`, ""},
	} {
		path := filepath.Join(t.TempDir(), "info.json")
		os.WriteFile(path, []byte(c.info), 0o600)
		if got := runtimeFromInfo(path); got != c.want {
			t.Errorf("%s: got %q, want %q", c.info, got, c.want)
		}
	}
}
