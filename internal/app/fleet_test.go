package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/github"
	"github.com/mauza/ai-flow/internal/quota"
	"github.com/mauza/ai-flow/internal/store"
)

// fleetApp has two projects ("sandbox" and "other") on one fake GitHub that
// lists one open ai-flow draft that conflicts, and one foreign pull request.
func fleetApp(t *testing.T) *App {
	t.Helper()
	a, _ := reportApp(t, narrative)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/o/sandbox/pulls":
			created := time.Now().Add(-10 * 24 * time.Hour).UTC().Format(time.RFC3339)
			fmt.Fprintf(w, `[{"number":7,"html_url":"https://github.com/o/sandbox/pull/7","title":"Retry flaky CI","draft":true,"created_at":%q,"head":{"ref":"ai-flow/retry","sha":"abc"}},
				{"number":8,"html_url":"https://github.com/o/sandbox/pull/8","title":"mine","created_at":%q,"head":{"ref":"feature/mine","sha":"def"}}]`, created, created)
		case r.URL.Path == "/repos/o/other/pulls":
			fmt.Fprint(w, `[]`)
		case r.URL.Path == "/repos/o/sandbox/pulls/7":
			fmt.Fprint(w, `{"number":7,"state":"open","mergeable":false,"mergeable_state":"dirty"}`)
		case strings.HasSuffix(r.URL.Path, "/check-runs"):
			fmt.Fprint(w, `{"check_runs":[]}`)
		case strings.HasSuffix(r.URL.Path, "/status"):
			fmt.Fprint(w, `{"statuses":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	a.GitHub = github.New(srv.URL, "t")
	cfg := a.Cfg.Current()
	cfg.Catalog.Grants["repo/ai-flow-sandbox"].URL = "https://github.com/o/sandbox.git"
	cfg.Catalog.Grants["repo/other"] = &config.Grant{Kind: config.GrantGit, URL: "https://github.com/o/other.git"}
	other := *cfg.Projects["sandbox"]
	other.Metadata.Name = "other"
	other.Spec.Repo = "repo/other"
	other.Spec.Schedules = nil
	cfg.Projects["other"] = &other
	return a
}

func TestFleetEvidenceAcrossProjects(t *testing.T) {
	a := fleetApp(t)
	ctx := context.Background()
	cfg := a.Cfg.Current()

	for i, p := range []string{"sandbox", "other", "other"} {
		r := releaseRun(t, a, fmt.Sprintf("ci%d", i), store.RunFailed, "ci:failed")
		mark(t, a, r, map[string]any{"project": p, "current_node": "ci", "error": fmt.Sprintf("ci failed on abc123%d after %d attempts\nmore detail", i, i+2)})
	}
	lim := releaseRun(t, a, "lim", store.RunFailed)
	mark(t, a, lim, map[string]any{"project": "other", "current_node": "plan", "error": "upstream said 429 rate limit exceeded"})
	back := releaseRun(t, a, "back", store.RunFailed, "ship:merged", "live:deployed", "soak:degraded", "back:rolled_back")
	mark(t, a, back, map[string]any{"error": "error rate doubled"})
	waits := releaseRun(t, a, "waits", store.RunSucceeded)
	mark(t, a, waits, map[string]any{"pr_url": "https://github.com/o/sandbox/pull/7"})
	merged := releaseRun(t, a, "merged-since", store.RunSucceeded)
	mark(t, a, merged, map[string]any{"pr_url": "https://github.com/o/sandbox/pull/99"}) // no longer open

	if err := a.Engine.UpsertLedger(ctx, "other", engine.LedgerEntry{Key: "k", Title: "Bad cache", Status: engine.LedgerReverted, Summary: "broke login"}); err != nil {
		t.Fatal(err)
	}
	b := fmt.Sprintf(`{"start":1,"end":2,"heading":"2026-11-16 to 2026-11-22","markdown":"Shipped one page.\n\n### Shipped","created_at":%d}`, store.Now())
	if err := a.Store.SetKV(ctx, engine.ChangelogKey("other", 2), b); err != nil {
		t.Fatal(err)
	}
	cfg.Projects["sandbox"].Spec.Schedules = []config.ProjectSchedule{{Name: "improve", Every: flow.Duration{Duration: time.Hour}, Flow: "x"}}
	a.saveScheduleState(ctx, "sandbox", "improve", ScheduleState{LastStatus: "skipped", LastReason: "2 ai-flow pull request(s) wait to be merged or closed (max 2)", LastRunAt: store.Now() - 5*24*3600*1000})
	if err := a.Store.CreateProposal(ctx, &store.ImprovementProposal{ID: "p1", TargetKind: TargetPlanner, Target: "guidance", Title: "Tighten planner", BeforeHash: "h"}); err != nil {
		t.Fatal(err)
	}

	got, err := a.FleetEvidence(ctx, 7*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"## Fleet evidence (7d)",
		"3 run(s) in other, sandbox, node ci: ci failed on # after # attempts (e.g. `ci failed on abc1232 after 4 attempts`)",
		"### Failed on limits or quota\n\n- 1 run(s) in other, node plan:",
		"sandbox run " + waits.ID + " ended at https://github.com/o/sandbox/pull/7 (open draft)",
		"sandbox run " + back.ID + ": error rate doubled",
		"other reverted: Bad cache: broke login",
		"sandbox/improve (last started 5d ago): skipped: 2 ai-flow pull request(s)",
		"sandbox #7 Retry flaky CI, open 10d, draft, conflicting, no checks ran https://github.com/o/sandbox/pull/7",
		"pending improvement proposal p1 on planner:guidance",
		"other (2026-11-16 to 2026-11-22): Shipped one page.",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, not := range []string{"pull/99", "pull/8", "feature/mine"} {
		if strings.Contains(got, not) {
			t.Errorf("unexpected %q", not)
		}
	}
	if strings.Count(got, "run(s) in") != 2 {
		t.Errorf("want one cause group and one limit group:\n%s", got)
	}
	t.Logf("\n%s", got)
}

func TestFleetEvidenceWindowExcludesOlderRuns(t *testing.T) {
	a := fleetApp(t)
	old := releaseRun(t, a, "old", store.RunFailed, "ci:failed")
	mark(t, a, old, map[string]any{"error": "ancient failure", "finished_at": time.Now().Add(-30 * 24 * time.Hour).UnixMilli()})
	got, err := a.FleetEvidence(context.Background(), 7*24*time.Hour)
	if err != nil || strings.Contains(got, "ancient") {
		t.Fatalf("%v\n%s", err, got)
	}
}

func renderFleetForTest(t *testing.T, secs []fleetSection, budget int) string {
	t.Helper()
	got, err := renderFleet(t.Context(), "7d", secs, budget)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestFleetEvidenceTrimsLowestImpactToBudget(t *testing.T) {
	var items []fleetItem
	for i := 0; i < 400; i++ {
		items = append(items, fleetItem{fmt.Sprintf("failure number %03d %s", i, strings.Repeat("x", 60)), 500 + (i % 7)})
	}
	items = append(items, fleetItem{"THE WORST", 5000}, fleetItem{"low impact tail", 1})
	secs := []fleetSection{{title: "Failed runs by cause", items: items}, {title: "Quota", items: []fleetItem{{"a: mode hold", 700}}}}
	got := renderFleetForTest(t, secs, 4<<10)
	if len(got) > 4<<10 {
		t.Fatalf("%d bytes over budget", len(got))
	}
	for _, want := range []string{"THE WORST", "a: mode hold", "_Trimmed to fit 4 KB, lowest impact first: "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q", want)
		}
	}
	if strings.Contains(got, "low impact tail") {
		t.Error("the lowest impact item survived")
	}
	if !strings.Contains(got, " from Failed runs by cause") {
		t.Errorf("trim note names no section:\n%s", got[len(got)-200:])
	}
}

func TestFleetBudgetPreservesPriorityAndOrder(t *testing.T) {
	line := func(label string) string { return label + " " + strings.Repeat("x", 128) }
	secs := []fleetSection{
		{title: "A", items: []fleetItem{{line("first tie"), 50}, {line("highest"), 100}, {line("later tie"), 50}}},
		{title: "B", items: []fleetItem{{line("last tie"), 50}, {line("lowest"), 1}}, note: "nothing remains"},
	}
	const budget = 500
	got := renderFleetForTest(t, secs, budget)
	if len(got) > budget || !strings.Contains(got, "### A\n\n- "+line("first tie")+"\n- "+line("highest")+"\n") ||
		!strings.Contains(got, "### B\n\n- nothing remains\n") || !strings.Contains(got, "lowest impact first: 1 from A, 2 from B.") {
		t.Fatalf("want highest and earliest tie in original order, with three drops counted:\n%s", got)
	}
}

func TestFleetBudgetBoundaries(t *testing.T) {
	sections := func() []fleetSection {
		return []fleetSection{{title: "Evidence", items: []fleetItem{{strings.Repeat("x", 128) + "\u00e9", 1}}, note: "none"}}
	}
	full := renderFleetForTest(t, sections(), fleetBudget)
	t.Run("exact_fit", func(t *testing.T) {
		if got := renderFleetForTest(t, sections(), len(full)); got != full || strings.Contains(got, "Trimmed") {
			t.Fatalf("exact byte budget should keep all evidence: %q", got)
		}
	})
	t.Run("one_byte_short", func(t *testing.T) {
		budget := len(full) - 1
		if got := renderFleetForTest(t, sections(), budget); len(got) > budget || !strings.Contains(got, "lowest impact first: 1 from Evidence.") {
			t.Fatalf("one byte short should drop the item and account for it: %q", got)
		}
	})
	t.Run("report_overhead_exceeds_budget", func(t *testing.T) {
		const budget = 32
		if got := renderFleetForTest(t, sections(), budget); len(got) > budget {
			t.Fatalf("report is %d bytes for a %d-byte budget, even after all items were dropped", len(got), budget)
		}
	})
}

type cancelFleetUsage struct {
	quota.UsageReader
	cancel context.CancelFunc
}

func (u cancelFleetUsage) ModelUsageSince(context.Context, int64) (map[string]store.ModelUsage, error) {
	u.cancel()
	return nil, nil
}

func TestFleetBudgetHonorsCancellationAtSelection(t *testing.T) {
	a, _ := reportApp(t, narrative)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	for i := 0; i < 25; i++ {
		proposal := &store.ImprovementProposal{
			ID: fmt.Sprintf("p%d", i), TargetKind: TargetPlanner, Target: strings.Repeat("x", 600),
			Title: "Tighten planner", BeforeHash: "h",
		}
		if err := a.Store.CreateProposal(ctx, proposal); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := a.FleetEvidence(ctx, 24*time.Hour); err != nil || !strings.Contains(got, "_Trimmed to fit") {
		t.Fatalf("fixture must reach budget trimming: rendered %d bytes, err=%v", len(got), err)
	}

	// Quota usage is read after the oversized attention section is collected.
	// Cancel there so the selector receives a canceled context without a timer race.
	a.Quota = quota.New(a.Cfg, cancelFleetUsage{UsageReader: a.Store, cancel: cancel})
	got, err := a.FleetEvidence(ctx, 24*time.Hour)
	if ctx.Err() == nil {
		t.Fatal("quota fake was not called")
	}
	if !errors.Is(err, context.Canceled) || got != "" {
		t.Fatalf("budget selection ignored cancellation: rendered %d bytes, err=%v; want no report and context.Canceled", len(got), err)
	}
}

func TestFleetEvidenceCancellationDuringSelection(t *testing.T) {
	const wait = 5 * time.Second
	const budget = 1 << 10
	line := strings.Repeat("x", budget)
	// Even one of these lines exceeds the budget once report overhead is added,
	// so dropping the first item cannot finish selection.
	secs := []fleetSection{{title: "Evidence", items: []fleetItem{{line, 1}, {line, 2}}, note: "none"}}
	ctx, cancel := context.WithCancel(t.Context())
	entered, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	t.Cleanup(func() {
		cancel()
		unblock()
		select {
		case <-done:
		case <-time.After(wait):
			t.Error("selector did not exit after cleanup released the drop hook")
		}
	})

	var started int
	var got string
	var err error
	go func() {
		defer close(done)
		got, err = renderFleetWithDropHook(ctx, "7d", secs, budget, func() {
			started++
			if started == 1 {
				close(entered)
				<-release
			}
		})
	}()
	select {
	case <-entered:
	case <-done:
		t.Fatal("selector returned before starting the first drop")
	case <-time.After(wait):
		t.Fatal("selector did not reach the first drop")
	}
	cancel()
	unblock()
	select {
	case <-done:
	case <-time.After(wait):
		t.Fatal("selector did not return after cancellation")
	}
	if started != 1 {
		t.Errorf("selector started %d additional drop(s) after cancellation; want none", started-1)
	}
	if !errors.Is(err, context.Canceled) || got != "" {
		t.Errorf("selection returned %d report bytes, err=%v; want no report and context.Canceled", len(got), err)
	}
}

func TestParseWindow(t *testing.T) {
	if d, err := ParseWindow("7d"); err != nil || d != 7*24*time.Hour {
		t.Fatalf("%v %v", d, err)
	}
	for _, bad := range []string{"", "x", "5m", "200d"} {
		if _, err := ParseWindow(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
