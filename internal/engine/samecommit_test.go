package engine

import "testing"

// /api/version reports the full sha; the merge outcome may carry either form.
func TestSameCommitFullAgainstShort(t *testing.T) {
	full := "0123456789abcdef0123456789abcdef01234567"
	for _, b := range []string{full, full[:7], full[:12], "0123456789ABCDEF"} {
		if !sameCommit(full, b) || !sameCommit(b, full) {
			t.Errorf("%s should match %s", b, full)
		}
	}
	if sameCommit(full, "1123456") || sameCommit(full, "") {
		t.Error("different or empty must not match")
	}
}
