package engine_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/store"
)

func TestCreateRunRejectsRemovedActionStepModel(t *testing.T) {
	h := newHarness(t)
	const src = header + `  start: summarize_pr
  nodes:
    summarize_pr: {uses: preset/open-pull-request, model: ` + testModel + `, next: {done: $success}}
`
	fv := &store.FlowVersion{Name: "f", YAML: src, Project: "sandbox"}
	_, err := h.st.SaveFlow(h.ctx, fv)
	must(t, err)
	_, err = h.e.CreateRun(h.ctx, fv.Name, fv.Version, "")
	must(t, err)

	next := *h.cfg.Current()
	next.Catalog.Models = maps.Clone(next.Catalog.Models)
	delete(next.Catalog.Models, testModel)
	h.cfg.Publish(&next)

	r, err := h.e.CreateRun(h.ctx, fv.Name, fv.Version, "")
	if r != nil {
		t.Fatalf("unexpected queued run %s after removing model %q", r.ID, testModel)
	}
	want := `summarize_pr.model: unknown model "` + testModel + `"; select a configured model`
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("want saved flow start rejected with %q; got %v", want, err)
	}
}
