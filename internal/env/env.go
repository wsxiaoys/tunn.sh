// Package env parses the process environment shared by the tunn.sh client
// binaries. Bool is the single boolean parser: every client toggle is a
// positive name with an explicit default, so `0`/`false` turn it off and an
// unset or unrecognized value keeps the default.
package env

import (
	"os"
	"strings"
)

// Bool reports the boolean value of the environment variable name, falling back
// to def when it is unset, empty (after trimming surrounding spaces), or set to
// an unrecognized word. "1", "true", "yes" and "on" (any case) are true; "0",
// "false", "no" and "off" are false.
func Bool(name string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(name))) {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	}
	return def
}
