package unidler

import "testing"

func TestHostMatchesWildcard(t *testing.T) {
	tests := []struct {
		rule, host string
		want       bool
	}{
		{"*.example.com", "foo.example.com", true},
		{"*.example.com", "FOO.Example.com", true},
		{"*.example.com", "example.com", false},
		{"*.example.com", "a.b.example.com", false},
		{"*.example.com", ".example.com", false},
		{"example.com", "example.com", false},
		{"", "example.com", false},
	}
	for _, tt := range tests {
		if got := hostMatchesWildcard(tt.rule, tt.host); got != tt.want {
			t.Errorf("hostMatchesWildcard(%q, %q) = %v, want %v", tt.rule, tt.host, got, tt.want)
		}
	}
}
