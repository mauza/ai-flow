package engine_test

import (
	"context"
	"strings"
	"testing"
)

const northStarFlow = header + `  start: work
  nodes:
    work:
      type: agent
      model: ` + testModel + `
      prompt: work
      outcomes: [done]
      next: { done: $success }
`

func TestContextShowsProductNorthStar(t *testing.T) {
	h := newHarness(t)
	var asked []string
	h.e.SetNorthStar(func(_ context.Context, project string) string {
		asked = append(asked, project)
		return "## Mission\n\nMake widgets joyful."
	})
	id := h.flow(northStarFlow)
	r := h.run(id)
	res, err := h.e.Resolved(h.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	v, _ := h.st.LastVisit(h.ctx, id)
	md := h.e.ContextMarkdown(h.ctx, r, res, res.Nodes["work"], v.Seq)
	task, anchor := strings.Index(md, "## Task"), strings.Index(md, "## Product north star")
	if anchor < 0 || !strings.Contains(md, "Make widgets joyful.") {
		t.Fatalf("context lacks the north star:\n%s", md)
	}
	if anchor < task || anchor > strings.Index(md, "## Branch") {
		t.Errorf("north star should follow the task, near the top:\n%s", md)
	}
	if len(asked) != 1 || asked[0] != "sandbox" {
		t.Errorf("asked for projects %v, want [sandbox]", asked)
	}
}

func TestContextWithoutNorthStar(t *testing.T) {
	h := newHarness(t)
	id := h.flow(northStarFlow)
	r := h.run(id)
	res, _ := h.e.Resolved(h.ctx, r)
	v, _ := h.st.LastVisit(h.ctx, id)
	if md := h.e.ContextMarkdown(h.ctx, r, res, res.Nodes["work"], v.Seq); strings.Contains(md, "north star") {
		t.Errorf("no provider, no section:\n%s", md)
	}
	h.e.SetNorthStar(func(context.Context, string) string { return "" })
	if md := h.e.ContextMarkdown(h.ctx, r, res, res.Nodes["work"], v.Seq); strings.Contains(md, "north star") {
		t.Errorf("empty north star, no section:\n%s", md)
	}
}
