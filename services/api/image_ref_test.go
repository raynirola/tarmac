package main

import (
	"context"
	"errors"
	"net/netip"
	"strings"
	"testing"
)

// TestParseImageRef checks that references are normalised the way Docker does it.
func TestParseImageRef(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"nginx":                              "docker.io/library/nginx:latest",
		"nginx:1.27":                         "docker.io/library/nginx:1.27",
		"docker.io/nginx":                    "docker.io/library/nginx:latest",
		"index.docker.io/library/nginx:1.27": "docker.io/library/nginx:1.27",
		"acme/web":                           "docker.io/acme/web:latest",
		"ghcr.io/acme/web:1.4":               "ghcr.io/acme/web:1.4",
		"registry.example.com:5000/a/b/c:d":  "registry.example.com:5000/a/b/c:d",
		"localhost/x":                        "localhost/x:latest",
		"nginx@" + digest:                    "docker.io/library/nginx@" + digest,
		"nginx:1.27@" + digest:               "docker.io/library/nginx:1.27@" + digest,
	} {
		r, err := parseImageRef(in)
		if err != nil || r.String() != want {
			t.Errorf("parseImageRef(%q) = %q, %v; want %q", in, r.String(), err, want)
		}
	}
	for _, in := range []string{"", "Nginx", "nginx:", "a b", "nginx;id", "-x"} {
		if _, err := parseImageRef(in); err == nil {
			t.Errorf("parseImageRef(%q) should fail", in)
		}
	}
}

// TestNormaliseImageRef checks which references users may deploy: public images by
// any spelling, and never the platform's builds, image IDs or local and private
// registries.
func TestNormaliseImageRef(t *testing.T) {
	t.Setenv("REGISTRY_URL", "registry.tarmac.example:5050")
	hex64 := strings.Repeat("3f", 32)
	for _, c := range []struct {
		in   string
		want string // "" means refused
	}{
		{"nginx", "docker.io/library/nginx:latest"},
		{"nginx:1.27", "docker.io/library/nginx:1.27"},
		{"ghcr.io/acme/web:1.4", "ghcr.io/acme/web:1.4"},
		{"registry.example.com/acme/web:1", "registry.example.com/acme/web:1"},
		{"registry.example.com:8443/acme/web:1", "registry.example.com:8443/acme/web:1"},
		{"8.8.8.8:5000/acme/web", "8.8.8.8:5000/acme/web:latest"},
		{"docker.io/library/cafe:1", "docker.io/library/cafe:1"},

		// The platform's own images, however they're spelled.
		{"tarmac/svc_0a1b2c3d4e:1122334455", ""},
		{"docker.io/tarmac/svc_0a1b2c3d4e:1122334455", ""},
		{"index.docker.io/tarmac/svc_0a1b2c3d4e:1122334455", ""},
		{"ghcr.io/tarmac/svc_x:y", ""},
		{"tarmac/postgres-walg:17-v3", ""},
		{"tarmac/ws_0a1b2c3d4e/svc_0a1b2c3d4e:dep_1", ""},
		{"docker.io/tarmac/ws_0a1b2c3d4e/svc_0a1b2c3d4e:dep_1", ""},
		{"127.0.0.1:5050/tarmac/ws_0a1b2c3d4e/svc_0a1b2c3d4e:dep_1", ""},

		// Image IDs and ID prefixes.
		{"3f2a", ""},
		{"a1", ""},
		{hex64, ""},
		{"sha256:" + hex64, ""},
		{"sha256:3f2a", ""},

		// Local and private registries, by name or address.
		{"127.0.0.1:5050/tarmac/svc_x:y", ""},
		{"127.0.0.1:5050/acme/web", ""},
		{"localhost:5050/acme/web", ""},
		{"localhost/acme/web", ""},
		{"registry.localhost:5000/a/b", ""},
		{"registry.tarmac.example:5050/acme/web", ""},
		{"10.0.0.5:5000/a/b", ""},
		{"192.168.64.1:15050/a/b", ""},
		{"172.16.0.1/a/b", ""},
		{"100.100.100.100/a/b", ""},
		{"169.254.169.254/latest", ""},
		{"0.0.0.0:5000/a/b", ""},
		{"127.1:5000/a/b", ""},
		{"0x7f.1:5000/a/b", ""},
		{"host.docker.internal:5000/a/b", ""},
		{"host.lima.internal/a/b", ""},
		{"myregistry:5000/a/b", ""},
		{"nas.local/a/b", ""},
		{"router.home.arpa/a/b", ""},
		{"Nginx", ""},
	} {
		r, err := normaliseImageRef(c.in)
		switch {
		case c.want == "" && err == nil:
			t.Errorf("normaliseImageRef(%q) = %q, want it refused", c.in, r)
		case c.want != "" && (err != nil || r.String() != c.want):
			t.Errorf("normaliseImageRef(%q) = %q, %v; want %q", c.in, r, err, c.want)
		}
	}
}

// TestNormaliseImageRefMessages checks refusals explain themselves without naming
// anything about how the platform runs.
func TestNormaliseImageRefMessages(t *testing.T) {
	for in, want := range map[string]string{
		"3f2a":                            "image ID",
		"docker.io/tarmac/svc_x:y":        "reserved",
		"127.0.0.1:5050/tarmac/svc_x:y":   "reserved",
		"127.0.0.1:5050/acme/web":         "public registry",
		"host.docker.internal:5000/a/web": "public registry",
	} {
		_, err := normaliseImageRef(in)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("normaliseImageRef(%q) = %v, want an error about %q", in, err, want)
		}
		for _, internal := range []string{"node", "machine", "tunnel", "relay", "5050"} {
			if err != nil && strings.Contains(strings.ToLower(strings.ReplaceAll(err.Error(), in, "")), internal) {
				t.Errorf("normaliseImageRef(%q)'s error mentions %q: %v", in, internal, err)
			}
		}
	}
}

// TestPublicAddr checks which addresses count as the public internet.
func TestPublicAddr(t *testing.T) {
	for in, want := range map[string]bool{
		"8.8.8.8": true, "140.82.112.3": true, "2606:4700::1111": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.31.0.1": false, "192.168.5.2": false,
		"169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "255.255.255.255": false,
		"224.0.0.1": false, "198.18.0.1": false, "::1": false, "::": false, "fe80::1": false,
		"fd00::1": false, "::ffff:127.0.0.1": false, "::ffff:8.8.8.8": true, "64:ff9b::a00:1": false,
		"64:ff9b::808:808": true,
	} {
		if got := publicAddr(netip.MustParseAddr(in)); got != want {
			t.Errorf("publicAddr(%s) = %v, want %v", in, got, want)
		}
	}
}

// TestCheckRegistryHost checks registry names are refused when they resolve to a
// private address, or don't resolve, and that well-known registries aren't looked up.
func TestCheckRegistryHost(t *testing.T) {
	dns := map[string][]string{
		"registry.example.com": {"93.184.216.34"},
		"sneaky.example.com":   {"93.184.216.34", "127.0.0.1"},
		"metadata.example.com": {"169.254.169.254"},
	}
	defer func(f func(context.Context, string) ([]netip.Addr, error)) { lookupRegistryIPs = f }(lookupRegistryIPs)
	looked := map[string]bool{}
	lookupRegistryIPs = func(_ context.Context, host string) ([]netip.Addr, error) {
		looked[host] = true
		var ips []netip.Addr
		for _, s := range dns[host] {
			ips = append(ips, netip.MustParseAddr(s))
		}
		if len(ips) == 0 {
			return nil, errors.New("no such host")
		}
		return ips, nil
	}
	for in, ok := range map[string]bool{
		"registry.example.com/a/b:1": true,
		"sneaky.example.com/a/b":     false,
		"metadata.example.com/a/b":   false,
		"missing.example.com/a/b":    false,
		"nginx:1.27":                 true,
		"ghcr.io/acme/web:1.4":       true,
	} {
		_, err := checkPullImage(context.Background(), in)
		if (err == nil) != ok {
			t.Errorf("checkPullImage(%q) = %v, want ok=%v", in, err, ok)
		}
	}
	if looked["docker.io"] || looked["ghcr.io"] {
		t.Error("well-known public registries shouldn't be looked up")
	}
}

// TestCheckServiceImage checks a deployment can only reuse its own service's builds,
// or registry images a user could deploy.
func TestCheckServiceImage(t *testing.T) {
	svc := Service{ID: "svc_0a1b2c3d4e", Name: "web", env: Environment{project: Project{WorkspaceID: "ws_5566778899"}}}
	for image, ok := range map[string]bool{
		"tarmac/ws_5566778899/svc_0a1b2c3d4e:1122334455":     true,
		"tarmac/ws_ffffffffff/svc_0a1b2c3d4e:1122334455":     false,
		"tarmac/ws_5566778899/svc_ffffffffff:1122334455":     false,
		"docker.io/tarmac/ws_5566778899/svc_0a1b2c3d4e:1":    false,
		"127.0.0.1:5050/tarmac/ws_5566778899/svc_0a1b2c3d4e": false,
		"tarmac/svc_0a1b2c3d4e:1122334455":                   false,
		"tarmac/svc_ffffffffff:1122334455":                   false,
		"tarmac/svc_0a1b2c3d4ef:1122334455":                  false,
		"tarmac/postgres-walg:17":                            false,
		"docker.io/library/nginx:1.27":                       true,
		"nginx:1.27":                                         true,
		"docker.io/tarmac/svc_0a1b2c3d4e:1122334455":         false,
		"127.0.0.1:5050/tarmac/svc_ffffffffff:1":             false,
		"3f2a":                                               false,
	} {
		if err := checkServiceImage(svc, image); (err == nil) != ok {
			t.Errorf("checkServiceImage(%q) = %v, want ok=%v", image, err, ok)
		}
	}
}

// TestRunImage checks containers start from a registry image's full name, so Docker
// can't read it as a local tag or an image ID.
func TestRunImage(t *testing.T) {
	for in, want := range map[string]string{
		"nginx:1.27":                       "docker.io/library/nginx:1.27",
		"ghcr.io/acme/web:1.4":             "ghcr.io/acme/web:1.4",
		"tarmac/svc_0a1b2c3d4e:1122334455": "tarmac/svc_0a1b2c3d4e:1122334455",
		"3f2a":                             "3f2a", // refused before it's run
	} {
		if got := runImage(in); got != want {
			t.Errorf("runImage(%q) = %q, want %q", in, got, want)
		}
	}
}
