package github

import "testing"

func TestCISkipMarker(t *testing.T) {
	for _, tc := range []struct{ message, want string }{
		{"subject [skip ci]", "[skip ci]"},
		{"subject\n\nbody [ci skip]", "[ci skip]"},
		{"subject\n\nbody [no ci]", "[no ci]"},
		{"subject\n\nbody [skip actions]", "[skip actions]"},
		{"subject\n\nbody [ACTIONS SKIP]", "[ACTIONS SKIP]"},
		{"subject\n\nbody\n\n\nFixes: #9\nskip-checks:true\n", "skip-checks:true"},
		{"subject\r\n\r\n\r\nskip-checks: true\r\n", "skip-checks: true"},
		{"subject\n\nSee [skip ci details]", ""},
		{"skip-checks: true", ""},
		{"subject\n\nskip-checks: false", ""},
		{"subject\n\nskip-checks: true\n\nMore body text.", ""},
		{"subject\n\nNo special directives", ""},
	} {
		if got := ciSkipMarker(tc.message); got != tc.want {
			t.Errorf("ciSkipMarker(%q) = %q, want %q", tc.message, got, tc.want)
		}
	}
}
