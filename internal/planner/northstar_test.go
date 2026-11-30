package planner

import (
	"context"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/config"
)

func TestSystemPromptCarriesNorthStar(t *testing.T) {
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	proj := cfg.Projects["sandbox"]
	p := New(cfg, nil, nil)
	if got := p.systemPrompt(proj); strings.Contains(got, "north star") {
		t.Error("no provider, no section")
	}
	var asked string
	p.SetNorthStar(func(_ context.Context, project string) string {
		asked = project
		return "## Principles\n\nNever lose data."
	})
	got := p.systemPrompt(proj)
	if asked != "sandbox" || !strings.Contains(got, "## Product north star") || !strings.Contains(got, "Never lose data.") {
		t.Errorf("planner prompt lacks the north star (asked %q)", asked)
	}
	p.SetNorthStar(func(context.Context, string) string { return "" })
	if got := p.systemPrompt(proj); strings.Contains(got, "north star") {
		t.Error("empty north star, no section")
	}
}
