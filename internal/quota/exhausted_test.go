package quota

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/store"
)

type memKV map[string]string

func (m memKV) GetKV(_ context.Context, k string) (string, error) {
	if v, ok := m[k]; ok {
		return v, nil
	}
	return "", store.ErrNotFound
}
func (m memKV) SetKV(_ context.Context, k, v string) error { m[k] = v; return nil }
func (m memKV) WriteKV(_ context.Context, set map[string]string, del []string) error {
	for k, v := range set {
		m[k] = v
	}
	for _, k := range del {
		delete(m, k)
	}
	return nil
}
func (m memKV) ListKV(_ context.Context, prefix string) (map[string]string, error) {
	out := map[string]string{}
	for k, v := range m {
		if strings.HasPrefix(k, prefix) {
			out[k] = v
		}
	}
	return out, nil
}

func upstreamStatus(t *testing.T, tr *Tracker, name string) UpstreamStatus {
	t.Helper()
	for _, u := range tr.Snapshot(context.Background()).Upstreams {
		if u.Name == name {
			return u
		}
	}
	t.Fatalf("no upstream %s", name)
	return UpstreamStatus{}
}

func TestQuotaExhaustedHoldsUntilReset(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	tr := New(testConfig(""), fakeUsage{}) // ~0% local usage: would boost
	tr.now = func() time.Time { return now }

	if u := upstreamStatus(t, tr, "antigravity"); u.Mode != ModeBoost {
		t.Fatalf("precondition: want boost, got %s", u.Mode)
	}
	tr.RecordQuotaExhausted("antigravity", 95*time.Hour)

	u := upstreamStatus(t, tr, "antigravity")
	if u.Mode != ModeHold || u.ConcurrencyCap != 0 || u.ExhaustedUntil != now.Add(95*time.Hour).UnixMilli() {
		t.Fatalf("want hold until reset, got %+v", u)
	}
	if !strings.Contains(u.Reason, "quota exhausted") {
		t.Fatalf("reason = %q", u.Reason)
	}
	for _, w := range u.Windows {
		if w.UsedPercent != 100 || w.Mode != ModeHold {
			t.Fatalf("window should read exhausted regardless of local estimate: %+v", w)
		}
	}

	// Past the RecordLimitHit 2h clamp, still held.
	tr.now = func() time.Time { return now.Add(90 * time.Hour) }
	if u := upstreamStatus(t, tr, "antigravity"); u.Mode != ModeHold {
		t.Fatalf("want hold at +90h, got %+v", u)
	}
	tr.now = func() time.Time { return now.Add(95*time.Hour + time.Second) }
	if u := upstreamStatus(t, tr, "antigravity"); u.Mode == ModeHold || u.ExhaustedUntil != 0 {
		t.Fatalf("want released after reset, got %+v", u)
	}
}

func TestQuotaExhaustedDefaultsToFiveHours(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	tr := New(testConfig(""), fakeUsage{})
	tr.now = func() time.Time { return now }
	tr.RecordQuotaExhausted("antigravity", 0)
	if got := upstreamStatus(t, tr, "antigravity").ExhaustedUntil; got != now.Add(5*time.Hour).UnixMilli() {
		t.Fatalf("until = %d", got)
	}
}

func TestQuotaExhaustedPersists(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	kv := memKV{}
	tr := New(testConfig(""), fakeUsage{})
	tr.now = func() time.Time { return now }
	if err := tr.SetStateStore(t.Context(), kv); err != nil {
		t.Fatal(err)
	}
	tr.RecordQuotaExhausted("antigravity", 10*time.Hour)

	tr2 := New(testConfig(""), fakeUsage{})
	tr2.now = func() time.Time { return now.Add(time.Hour) }
	if err := tr2.SetStateStore(t.Context(), kv); err != nil {
		t.Fatal(err)
	}
	if u := upstreamStatus(t, tr2, "antigravity"); u.Mode != ModeHold {
		t.Fatalf("restart lost the exhaustion: %+v", u)
	}
}

func TestQuotaExhaustedHoldsScheduleAndTellsPlanner(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	cfg := testConfig("")
	cfg.Catalog.Planner.Model = "gemini-4-neon-high" // schedules pace on the planner's upstream
	tr := New(cfg, fakeUsage{})
	tr.now = func() time.Time { return now }
	tr.RecordQuotaExhausted("antigravity", 95*time.Hour)

	if dec := tr.ScheduleDecision(context.Background(), "app", 1); !dec.Hold || dec.EffectiveMaxActive != 0 {
		t.Fatalf("want schedule hold, got %+v", dec)
	}
	if s := tr.PlannerSummary(context.Background(), "app"); !strings.Contains(s, "do not assign") {
		t.Fatalf("planner summary must forbid exhausted upstream:\n%s", s)
	}
	if until, ok := tr.Unavailable("antigravity"); !ok || !until.Equal(now.Add(95*time.Hour)) {
		t.Fatalf("Unavailable = %v %v", until, ok)
	}
	if _, ok := tr.Unavailable("home"); ok {
		t.Fatal("home must stay available")
	}
}
