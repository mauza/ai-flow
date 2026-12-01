package quota

import (
	"testing"
	"time"
)

func TestQuotaExhaustedHoldIsClamped(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	kv := memKV{}
	tr := New(testConfig(""), fakeUsage{})
	tr.now = func() time.Time { return now }
	if err := tr.SetStateStore(t.Context(), kv); err != nil {
		t.Fatal(err)
	}

	tr.RecordQuotaExhausted("antigravity", 1000*24*time.Hour)
	until, ok := tr.Unavailable("antigravity")
	if !ok || !until.Equal(now.Add(MaxExhaustedFor)) {
		t.Fatalf("until = %v, want %v", until, now.Add(MaxExhaustedFor))
	}

	// A far-future value already stored (by an older build) is clamped on load.
	kv[exhaustedKeyPrefix+"antigravity"] = now.Add(3650 * 24 * time.Hour).UTC().Format(time.RFC3339)
	tr2 := New(testConfig(""), fakeUsage{})
	tr2.now = func() time.Time { return now }
	if err := tr2.SetStateStore(t.Context(), kv); err != nil {
		t.Fatal(err)
	}
	if until, _ := tr2.Unavailable("antigravity"); !until.Equal(now.Add(MaxExhaustedFor)) {
		t.Fatalf("loaded until = %v", until)
	}

	// The bound is stored, so a later restart does not renew it.
	later := now.Add(24 * time.Hour)
	tr3 := New(testConfig(""), fakeUsage{})
	tr3.now = func() time.Time { return later }
	if err := tr3.SetStateStore(t.Context(), kv); err != nil {
		t.Fatal(err)
	}
	if until, _ := tr3.Unavailable("antigravity"); !until.Equal(now.Add(MaxExhaustedFor)) {
		t.Fatalf("restart renewed the hold: until = %v, want %v", until, now.Add(MaxExhaustedFor))
	}

	// And the hold expires on its own.
	tr.now = func() time.Time { return now.Add(MaxExhaustedFor + time.Second) }
	if _, ok := tr.Unavailable("antigravity"); ok {
		t.Fatal("hold should have expired")
	}
}
