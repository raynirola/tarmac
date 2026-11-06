// Verb dispatch for commands whose verbs are chosen by their positional
// arguments (tarmac env, tarmac github, tarmac volume, ...): each command keeps
// an ordered table of verbs instead of one switch, so adding a verb is adding
// a row and a function.

package main

import "slices"

// verb is one subcommand of a command group: match says whether it handles
// the positional arguments, and run does it with the group's parsed arguments.
type verb[A any] struct {
	match func(pos []string) bool
	run   func(a A) error
}

// runVerb runs the first of verbs whose match accepts pos, passing it a, and
// returns its error. When none matches it returns usage.
func runVerb[A any](verbs []verb[A], pos []string, a A, usage error) error {
	for _, v := range verbs {
		if v.match(pos) {
			return v.run(a)
		}
	}
	return usage
}

// noneOr matches no positional arguments, or a first one among names, with
// any number after it.
func noneOr(names ...string) func([]string) bool {
	return func(pos []string) bool { return len(pos) == 0 || slices.Contains(names, pos[0]) }
}

// firstIs matches a first positional argument among names, with any number after it.
func firstIs(names ...string) func([]string) bool {
	return func(pos []string) bool { return len(pos) > 0 && slices.Contains(names, pos[0]) }
}

// argsN matches exactly n positional arguments, the first among names.
func argsN(n int, names ...string) func([]string) bool {
	return func(pos []string) bool { return len(pos) == n && slices.Contains(names, pos[0]) }
}
