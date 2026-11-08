package main

import "testing"

// TestGroups4 checks a key is shown in groups of four.
func TestGroups4(t *testing.T) {
	for in, want := range map[string]string{"": "", "ABC": "ABC", "ABCD": "ABCD", "ABCDE": "ABCD E", "ABCDEFGHIJKLMNOP": "ABCD EFGH IJKL MNOP"} {
		if got := groups4(in); got != want {
			t.Errorf("groups4(%q) = %q, want %q", in, got, want)
		}
	}
}
