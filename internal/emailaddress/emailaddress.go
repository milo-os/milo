// Package emailaddress compares email addresses the way Milo decides whose address one is.
package emailaddress

import "strings"

// Normalize returns the form of an address that comparisons and indexes use: without surrounding ASCII whitespace and
// with ASCII letters in lower case. Other characters stay as they are: Unicode folding turns some of them into ASCII
// letters, such as the Kelvin sign into k, and two people's addresses would count as one.
//
// docs/runbooks/contacts-with-another-users-address.md repeats this rule in jq.
func Normalize(address string) string {
	return strings.Map(func(r rune) rune {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, strings.Trim(address, " \t\n\v\f\r"))
}

// Same reports whether two addresses differ at most in ASCII case and surrounding ASCII whitespace.
func Same(a, b string) bool {
	return Normalize(a) == Normalize(b)
}
