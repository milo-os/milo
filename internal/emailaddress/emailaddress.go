// Package emailaddress compares email addresses the way Milo decides whose address one is.
package emailaddress

import "strings"

// Normalize returns the form of an address that comparisons and indexes use: without surrounding spaces and in
// lower case.
func Normalize(address string) string {
	return strings.ToLower(strings.TrimSpace(address))
}

// Same reports whether two addresses differ at most in case and surrounding spaces.
func Same(a, b string) bool {
	return Normalize(a) == Normalize(b)
}
