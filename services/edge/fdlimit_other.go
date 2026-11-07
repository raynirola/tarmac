//go:build !unix

package main

// fdLimit is 0: the limit on open files isn't known here.
func fdLimit() int { return 0 }
