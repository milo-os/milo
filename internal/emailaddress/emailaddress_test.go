package emailaddress

import "testing"

func TestSame(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want bool
	}{
		{"user@example.com", "user@example.com", true},
		{" User@Example.COM\t", "user@example.com", true},
		{"user@example.com", "other@example.com", false},
		{"user+tag@example.com", "user@example.com", false},
		{"", " ", true},
		{" \t\n\v\f\ruser@example.com \t\n\v\f\r", "user@example.com", true},
		{"\u212Aim@example.com", "kim@example.com", false},        // Kelvin sign
		{"\u0130da@example.com", "ida@example.com", false},        // dotted capital I
		{"\u00C9mil@example.com", "\u00E9mil@example.com", false}, // no folding outside ASCII at all
		{"\u00A0user@example.com", "user@example.com", false},     // no-break space
		{"\u3000user@example.com", "user@example.com", false},     // ideographic space
	} {
		if got := Same(tt.a, tt.b); got != tt.want {
			t.Errorf("Same(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}
