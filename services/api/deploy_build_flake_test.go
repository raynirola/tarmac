package main

import "testing"

// TestNetFlake checks that network hiccups in build output are spotted, even split
// across writes, and that an app's own failures aren't taken for one.
func TestNetFlake(t *testing.T) {
	for _, c := range []struct {
		writes []string
		want   bool
	}{
		{[]string{"#10 13.50 mise ERROR ... dns error: error resolving DNS: failed to lookup address information: Try again\n"}, true},
		{[]string{"npm ERR! network read ECONNRESET: connection re", "set by peer\n"}, true},
		{[]string{"#13 ERROR: failed to calculate checksum: \"/Gemfile.lock\": not found\n"}, false},
		{[]string{"error[E0308]: mismatched types\n", "could not compile `app`\n"}, false},
	} {
		f := &netFlake{}
		for _, w := range c.writes {
			f.Write([]byte(w))
		}
		if (f.seen != "") != c.want {
			t.Errorf("%q: seen %q, want flake=%v", c.writes, f.seen, c.want)
		}
	}
}
