//go:build unix

package main

import "syscall"

// fdLimit is the process's limit on open files (which Go raises to the hard limit at
// start), or 0 if it can't be told.
func fdLimit() int {
	var r syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &r); err != nil || r.Cur == 0 {
		return 0
	}
	return int(min(r.Cur, 1<<24))
}
