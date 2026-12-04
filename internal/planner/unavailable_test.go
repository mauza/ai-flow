package planner

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/flow"
	"github.com/mauza/ai-flow/internal/llm"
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

func TestPlannerOmitsAndRejectsUnavailableModel(t *testing.T) {
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Catalog.Models["retired"] = &config.Model{Upstream: "antigravity", Model: "gemini-3.8-flash-low"}
	cfg.Catalog.Models["ok"] = &config.Model{Upstream: "home", Model: "ok"}
	cfg.Projects["sandbox"].Spec.Allow.Models = []string{"retired", "ok"}
	p := New(cfg, nil, nil)
	p.SetModelUnavailable(func(name string) (string, bool) {
		if name == "retired" {
			return "retired slug", true
		}
		return "", false
	})
	prompt := p.systemPrompt(cfg.Projects["sandbox"])
	if strings.Contains(prompt, "`retired`") || !strings.Contains(prompt, "`ok`") {
		t.Fatalf("menu must omit retired model and keep ok model:\n%s", prompt)
	}
	src := `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: test, project: sandbox}
spec:
  start: ask
  nodes:
    ask:
      type: llm
      model: retired
      prompt: Summarize.
      outcomes: [ok]
      next: {ok: $success}
`
	issues := p.validate(src, true)
	if len(issues) != 1 || issues[0].Node != "ask" || issues[0].Field != "model" || !strings.Contains(issues[0].Message, "retired slug") {
		t.Fatalf("expected retired-model validation error, got %+v", issues)
	}
}

func TestPlanRepairsUnavailableResolvedModels(t *testing.T) {
	const start = `spec:
  budget: {tokens: 123456}
  start: audit
  nodes:
    audit:
      uses: template/continuous-audit
      next: {created: $success, clean: $success}
`
	cfg, err := config.Load("../../deploy/config")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Catalog.Planner.Model = "test"
	cfg.Catalog.Planner.Stream = false
	cfg.Catalog.Planner.MaxAttempts = 2
	cfg.Catalog.Models["test"] = &config.Model{Upstream: "test", Model: "test"}
	cfg.Catalog.Models["held"] = &config.Model{Upstream: "held", Model: "held"}
	cfg.Catalog.Presets["codebase-audit"].Node.Model = "held"
	cfg.Projects["sandbox"].Spec.Allow.Models = []string{"test", "held"}
	calls := 0
	var exhausted atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []llm.Message
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		calls++
		reply := start
		if calls == 1 {
			if !strings.Contains(req.Messages[0].Content, "- `held`:") {
				t.Error("precondition: selected model should still be in the initial menu")
			}
			// The first candidate has selected the preset's model, but quota
			// runs out before the planner can validate the reply.
			exhausted.Store(true)
		} else if calls == 2 {
			for _, want := range []string{"audit_audit", "held", "2026-11-30T12:00:00Z", "override"} {
				if !strings.Contains(req.Messages[len(req.Messages)-1].Content, want) {
					t.Errorf("repair prompt missing %q: %+v", want, req.Messages[len(req.Messages)-1])
				}
			}
			reply = strings.Replace(start, "uses: template/continuous-audit", "uses: template/continuous-audit\n      model: test", 1)
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": "```yaml\n" + reply + "```"}}}})
	}))
	defer upstream.Close()
	cfg.Env.LLM.Upstreams["test"] = config.Upstream{BaseURL: upstream.URL}
	p := New(cfg, llm.New(cfg), nil)
	req := Request{FlowName: "test", Project: "sandbox", Title: "Test"}
	until := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	p.SetUpstreamUnavailable(func(up string) (time.Time, bool) { return until, up == "held" && exhausted.Load() })
	res, err := p.Plan(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Valid || res.Attempts != 2 || len(res.Repairs) != 1 {
		t.Fatalf("expected repair and a valid plan, got %+v", res)
	}
	f, err := flow.Parse([]byte(res.YAML))
	if err != nil {
		t.Fatal(err)
	}
	if f.Spec.Budget == nil || f.Spec.Budget.Tokens != 123456 {
		t.Fatalf("unexpected budget: %+v", f.Spec.Budget)
	}
}

func TestGeneratedValidationChecksInheritedModels(t *testing.T) {
	const base = `apiVersion: ai-flow/v1alpha1
kind: Flow
metadata: {name: test, project: sandbox}
spec:
  start: ask
  nodes:
    ask:
      type: llm
      prompt: Check the result.
      outcomes: [ok]
      next: {ok: $success}
`
	for _, tc := range []struct {
		name   string
		config func(*config.Config)
		extra  string
		field  string
	}{
		{name: "flow default", extra: "  defaults: {model: held}\n", field: "model"},
		{name: "project default", config: func(cfg *config.Config) {
			cfg.Projects["sandbox"].Spec.Defaults = &flow.Node{Model: "held"}
		}, field: "model"},
		{name: "catalog default", config: func(cfg *config.Config) {
			cfg.Projects["sandbox"].Spec.Defaults = nil
			cfg.Catalog.Defaults.Model = "held"
		}, field: "model"},
		{name: "effective fallback", extra: "  defaults: {llm: {model: available, fallbacks: [held]}}\n", field: "llm.fallbacks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, err := config.Load("../../deploy/config")
			if err != nil {
				t.Fatal(err)
			}
			cfg.Catalog.Models["held"] = &config.Model{Upstream: "hold", Model: "held"}
			cfg.Catalog.Models["available"] = &config.Model{Upstream: "ok", Model: "available"}
			cfg.Projects["sandbox"].Spec.Allow.Models = []string{"held", "available"}
			if tc.config != nil {
				tc.config(cfg)
			}
			src := strings.Replace(base, "spec:\n", "spec:\n"+tc.extra, 1)
			p := New(cfg, nil, nil)
			if issues := p.validate(src, false); len(issues) != 0 {
				t.Fatalf("ordinary validation reports issues: %v", issues)
			}
			p.SetUpstreamUnavailable(func(up string) (time.Time, bool) {
				return time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), up == "hold"
			})
			issues := p.validate(src, true)
			if len(issues) != 1 || issues[0].Node != "ask" || issues[0].Field != tc.field || !strings.Contains(issues[0].Message, "held until") {
				t.Fatalf("expected one held-upstream error on ask.%s, got %v", tc.field, issues)
			}
		})
	}
}
