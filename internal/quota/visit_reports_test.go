package quota

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/store"
)

func checkVisitHold(t *testing.T, tr *Tracker, scope string, want time.Time) {
	t.Helper()
	got, held := tr.Unavailable(scope)
	if held != !want.IsZero() || (held && !got.Equal(want)) {
		t.Fatalf("%s: hold = %v (%t), want %v", scope, got, held, want)
	}
}

func TestVisitQuotaReportBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name  string
		reset time.Duration
		cap   time.Duration
	}{
		{"short reset", 5 * time.Minute, 5 * time.Minute},
		{"missing reset", 0, time.Hour},
		{"negative reset", -time.Second, time.Hour},
		{"long reset", 4 * time.Hour, time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			received := time.Unix(2_000_000, 123456789)
			now := received.Add(time.Second) // receipt, not processing time, starts the window
			tr := New(testConfig(""), fakeUsage{})
			tr.now = func() time.Time { return now }
			first := &store.Visit{RunID: "run", Seq: 1}
			second := &store.Visit{RunID: "run", Seq: 2}
			tr.RecordVisitQuotaReport("antigravity", first, received, tc.reset)
			expires := received.Add(tc.cap)
			checkVisitHold(t, tr, "antigravity", expires)
			if got := upstreamStatus(t, tr, "antigravity").ExhaustedUntil; got != expires.UnixMilli() {
				t.Fatalf("snapshot hold = %d, want %d", got, expires.UnixMilli())
			}
			now = expires
			tr.RecordVisitQuotaReport("antigravity", first, now, 6*time.Hour)
			checkVisitHold(t, tr, "antigravity", time.Time{})
			tr.RecordVisitQuotaReport("antigravity", second, now, 6*time.Hour)
			checkVisitHold(t, tr, "antigravity", now.Add(time.Hour))
			tr.RecordVisitQuotaReport("antigravity", first, now, 6*time.Hour)
			checkVisitHold(t, tr, "antigravity", now.Add(time.Hour))
		})
	}
}

func TestVisitQuotaReportScopeAndProviderSignal(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	tr := New(testConfig(""), fakeUsage{})
	tr.now = func() time.Time { return now }
	first, second := &store.Visit{RunID: "a", Seq: 1}, &store.Visit{RunID: "b", Seq: 1}
	tr.RecordVisitQuotaReport("antigravity", first, now, 9*time.Hour)
	tr.RecordVisitQuotaReport("home", second, now, 9*time.Hour)
	checkVisitHold(t, tr, "home", now.Add(time.Hour))
	checkVisitHold(t, tr, "antigravity", now.Add(time.Hour))

	// Provider-owned errors still impose their own bounded hold immediately.
	tr.RecordQuotaExhausted("antigravity", 3*time.Hour)
	tr.RecordVisitQuotaReport("antigravity", &store.Visit{RunID: "c", Seq: 1}, now, time.Minute)
	checkVisitHold(t, tr, "antigravity", now.Add(3*time.Hour))
	checkVisitHold(t, tr, "home", now.Add(time.Hour))
}

func TestVisitQuotaReportConcurrentAndPersisted(t *testing.T) {
	for _, distinct := range []bool{false, true} {
		name := "same visit"
		if distinct {
			name = "distinct visits"
		}
		t.Run(name, func(t *testing.T) {
			const scope = "antigravity"
			st, err := store.Open(filepath.Join(t.TempDir(), "quota.db"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { st.Close() })
			now := time.Unix(2_000_000, 123456789)
			load := func() *Tracker {
				t.Helper()
				tr := New(testConfig(""), fakeUsage{})
				tr.now = func() time.Time { return now }
				if err := tr.SetStateStore(t.Context(), st); err != nil {
					t.Fatal(err)
				}
				return tr
			}
			tr := load()
			first := &store.Visit{RunID: "run", Seq: 1, Deadline: now.Add(2 * MaxExhaustedFor).UnixMilli()}
			second := first
			if distinct {
				second = &store.Visit{RunID: first.RunID, Seq: 2, Deadline: first.Deadline}
			}
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range 16 {
				visit := first
				if i%2 == 1 {
					visit = second
				}
				wg.Go(func() {
					<-start
					tr.RecordVisitQuotaReport(scope, visit, now, 2*MaxExhaustedFor)
				})
			}
			close(start)
			wg.Wait()
			until := now.Add(time.Hour)
			if distinct {
				until = now.Add(MaxExhaustedFor)
			}
			checkVisitHold(t, tr, scope, until)
			tr = load()
			checkVisitHold(t, tr, scope, until)
			if !distinct {
				// A timely distinct visit can promote persisted pending evidence.
				now = until.Add(-time.Nanosecond)
				tr.RecordVisitQuotaReport(scope, first, now, 2*MaxExhaustedFor)
				checkVisitHold(t, tr, scope, until)
				tr.RecordVisitQuotaReport(scope, &store.Visit{RunID: "other", Seq: 1}, now, 4*time.Hour)
				until = now.Add(4 * time.Hour)
				checkVisitHold(t, load(), scope, until)
			}
			now = until
			tr = load()
			tr.RecordVisitQuotaReport(scope, first, now, 4*time.Hour)
			tr.RecordVisitQuotaReport(scope, second, now, 4*time.Hour)
			checkVisitHold(t, tr, scope, time.Time{})
		})
	}
}

func TestVisitQuotaReportUsesEarlierAbsoluteReset(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second time.Duration
		want          time.Duration
	}{
		{"longer duration arrives first", 4 * time.Hour, 3*time.Hour + 50*time.Minute, 4 * time.Hour},
		{"second absolute reset is earlier", 5 * time.Hour, 3 * time.Hour, 3*time.Hour + 20*time.Minute},
		{"shorter duration arrives first", 3*time.Hour + 50*time.Minute, 4 * time.Hour, 3*time.Hour + 50*time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const scope = "antigravity"
			start := time.Unix(2_000_000, 0)
			now := start
			tr := New(testConfig(""), fakeUsage{})
			tr.now = func() time.Time { return now }
			tr.RecordVisitQuotaReport(scope, &store.Visit{RunID: "a", Seq: 1}, now, tc.first)
			now = start.Add(20 * time.Minute)
			tr.RecordVisitQuotaReport(scope, &store.Visit{RunID: "b", Seq: 1}, now, tc.second)
			checkVisitHold(t, tr, scope, start.Add(tc.want))
		})
	}
}

type failingVisitQuotaKV struct {
	memKV
	fail bool
}

func (kv *failingVisitQuotaKV) WriteKV(ctx context.Context, set map[string]string, del []string) error {
	if kv.fail {
		return errors.New("injected quota write failure")
	}
	return kv.memKV.WriteKV(ctx, set, del)
}

func TestVisitQuotaReportWriteFailure(t *testing.T) {
	for _, phase := range []string{"initial", "promotion"} {
		t.Run(phase, func(t *testing.T) {
			const scope = "antigravity"
			now := time.Unix(2_000_000, 0)
			kv := &failingVisitQuotaKV{memKV: memKV{}}
			load := func() *Tracker {
				t.Helper()
				tr := New(testConfig(""), fakeUsage{})
				tr.now = func() time.Time { return now }
				if err := tr.SetStateStore(t.Context(), kv); err != nil {
					t.Fatal(err)
				}
				return tr
			}
			tr := load()
			var before time.Time
			after := now.Add(time.Hour)
			if phase == "promotion" {
				tr.RecordVisitQuotaReport(scope, &store.Visit{RunID: "first", Seq: 1}, now, 3*time.Hour)
				before, after = now.Add(time.Hour), now.Add(3*time.Hour)
			}
			report := &store.Visit{RunID: "retry", Seq: 1}
			stored := maps.Clone(kv.memKV)
			kv.fail = true
			tr.RecordVisitQuotaReport(scope, report, now, 4*time.Hour)
			if !maps.Equal(kv.memKV, stored) {
				t.Fatalf("failed write changed stored state: got %v, want %v", kv.memKV, stored)
			}
			checkVisitHold(t, tr, scope, before)
			reloaded := load()
			checkVisitHold(t, reloaded, scope, before)

			kv.fail = false
			// Both the live and restored trackers must accept the failed visit's retry.
			tr.RecordVisitQuotaReport(scope, report, now, 4*time.Hour)
			checkVisitHold(t, tr, scope, after)
			reloaded.RecordVisitQuotaReport(scope, report, now, 4*time.Hour)
			checkVisitHold(t, reloaded, scope, after)
			checkVisitHold(t, load(), scope, after)
		})
	}
}

func TestVisitQuotaReceiptPruning(t *testing.T) {
	const scope = "antigravity"
	now := time.Unix(2_000_000, 0)
	deadline := now.Add(2 * time.Hour)
	v := &store.Visit{RunID: "run", Seq: 1, Deadline: deadline.UnixMilli()}
	kv := memKV{}
	load := func() *Tracker {
		t.Helper()
		tr := New(testConfig(""), fakeUsage{})
		tr.now = func() time.Time { return now }
		if err := tr.SetStateStore(t.Context(), kv); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	tr := load()
	tr.RecordVisitQuotaReport(scope, v, now, 4*time.Hour)
	now = deadline.Add(-time.Nanosecond)
	tr.pruneVisitReceipts(t.Context())
	key := receiptKeyPrefix + "run/1"
	if _, ok := kv[key]; !ok {
		t.Fatal("receipt removed before visit deadline")
	}
	tr.RecordVisitQuotaReport(scope, v, now, 4*time.Hour)
	checkVisitHold(t, tr, scope, time.Time{})

	now = deadline
	tr.pruneVisitReceipts(t.Context())
	if _, ok := kv[key]; ok || len(tr.seen) != 0 {
		t.Fatal("receipt retained at visit deadline")
	}
	for _, tracker := range []*Tracker{tr, load()} {
		tracker.RecordVisitQuotaReport(scope, v, now, 4*time.Hour)
		checkVisitHold(t, tracker, scope, time.Time{})
	}
	if _, ok := kv[key]; ok {
		t.Fatal("expired replay recreated receipt")
	}
}

func TestDelayedVisitQuotaReportCannotPromote(t *testing.T) {
	received := time.Unix(2_000_000, 0)
	now := received.Add(time.Hour)
	tr := New(testConfig(""), fakeUsage{})
	tr.now = func() time.Time { return now }
	first, delayed := &store.Visit{RunID: "a", Seq: 1}, &store.Visit{RunID: "b", Seq: 1}
	tr.RecordVisitQuotaReport("antigravity", first, now, 4*time.Hour)
	tr.RecordVisitQuotaReport("antigravity", delayed, received, 4*time.Hour)
	tr.RecordVisitQuotaReport("antigravity", delayed, now, 4*time.Hour)
	checkVisitHold(t, tr, "antigravity", now.Add(time.Hour))
}

func TestExpiredPendingQuotaReportAfterRestart(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	kv := memKV{}
	load := func() *Tracker {
		t.Helper()
		tr := New(testConfig(""), fakeUsage{})
		tr.now = func() time.Time { return now }
		if err := tr.SetStateStore(t.Context(), kv); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	first := &store.Visit{RunID: "run", Seq: 1}
	load().RecordVisitQuotaReport("antigravity", first, now, 4*time.Hour)
	now = now.Add(time.Hour)
	tr := load()
	tr.RecordVisitQuotaReport("antigravity", first, now, 4*time.Hour)
	checkVisitHold(t, tr, "antigravity", time.Time{})
	tr.RecordVisitQuotaReport("antigravity", &store.Visit{RunID: "run", Seq: 2}, now, 4*time.Hour)
	checkVisitHold(t, tr, "antigravity", now.Add(time.Hour))
}
