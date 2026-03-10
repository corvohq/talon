package talon

import "fmt"

// assert panics with a formatted message if the condition is false.
// Used for internal invariants that must never be violated — not for
// user input validation or I/O errors.
func assert(cond bool, format string, args ...any) {
	if !cond {
		panic(fmt.Sprintf("talon: "+format, args...))
	}
}
