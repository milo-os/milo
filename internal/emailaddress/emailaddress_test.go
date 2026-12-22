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
	} {
		if got := Same(tt.a, tt.b); got != tt.want {
			t.Errorf("Same(%q, %q) = %v, want %v", tt.a, tt.b, got, tt.want)
		}
	}
}
