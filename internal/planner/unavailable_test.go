package planner

import (
	"strings"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
)

func TestPlannerMenuOmitsUnavailableUpstreamModels(t *testing.T) {
	cfg := &config.Config{
		Catalog: config.Catalog{Models: map[string]*config.Model{
			"gpt-fast":     {Upstream: "home", Model: "gpt-fast"},
			"gemini-flash": {Upstream: "antigravity", Model: "gemini-flash"},
		}},
		Projects: map[string]*config.Project{"app": {Metadata: config.ProjectMetadata{Name: "app"}}},
	}
	p := New(cfg, nil, nil)
	if prompt := p.systemPrompt(cfg.Projects["app"]); !strings.Contains(prompt, "`gemini-flash`") {
		t.Fatal("precondition: model should be on the menu")
	}
	p.SetUpstreamUnavailable(func(up string) (time.Time, bool) { return time.Now().Add(time.Hour), up == "antigravity" })
	prompt := p.systemPrompt(cfg.Projects["app"])
	if strings.Contains(prompt, "`gemini-flash`") || !strings.Contains(prompt, "`gpt-fast`") {
		t.Fatalf("menu must drop only the exhausted upstream's models:\n%s", prompt)
	}
}
