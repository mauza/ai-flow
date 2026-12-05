package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"time"

	"sigs.k8s.io/yaml"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/engine"
	"github.com/mauza/ai-flow/internal/store"
)

func comparisonField(edit ConfigEdit) string {
	if edit.Section == "presets" {
		return "prompt"
	}
	return "guidance"
}

func comparisonBeforeValue(cfg *config.Config, edit ConfigEdit) (json.RawMessage, error) {
	doc, _ := cfg.Docs()
	value, err := comparisonCatalogValue(doc, edit)
	if err != nil {
		return nil, err
	}
	return json.Marshal(value)
}

func comparisonCatalogValue(doc []byte, edit ConfigEdit) (any, error) {
	var cat map[string]any
	if err := yaml.Unmarshal(doc, &cat); err != nil {
		return nil, err
	}
	path := []string{edit.Name, comparisonField(edit)}
	if edit.Section == "presets" {
		path = append([]string{"presets"}, path...)
	}
	return getField(cat, path), nil
}

func comparisonMetrics(runs []store.CohortRun) store.CohortMetrics {
	m := store.CohortMetrics{Runs: len(runs)}
	var success, targeted int
	var tokens float64
	for _, r := range runs {
		if r.Succeeded {
			success++
		}
		if r.TargetedFailure {
			targeted++
		}
		if r.Tokens != nil {
			tokens += float64(*r.Tokens)
			m.TokenRuns++
		}
	}
	if m.Runs > 0 {
		s, f := float64(success)/float64(m.Runs), float64(targeted)/float64(m.Runs)
		m.SuccessRate, m.TargetedRate = &s, &f
	}
	if m.TokenRuns == m.Runs && m.Runs > 0 {
		mean := tokens / float64(m.Runs)
		m.MeanTokens = &mean
	}
	return m
}

func evaluateComparison(c *store.ImprovementComparison, candidates []store.CohortRun, at int64) *store.ComparisonEvaluation {
	d := &store.ComparisonEvaluation{At: at, Before: comparisonMetrics(c.Baseline), After: comparisonMetrics(candidates), Candidates: candidates}
	b, a := d.Before, d.After
	switch {
	case c.Superseded:
		d.State, d.Reason = store.ComparisonSuperseded, "a newer edit superseded the tested revision"
	case b.Runs < c.Window:
		d.State, d.Reason = store.ComparisonInsufficient, "frozen baseline has too few graded runs"
	case a.Runs < c.Window:
		d.State, d.Reason = store.ComparisonWaiting, "insufficient evidence: waiting for more attributed graded runs"
	case b.MeanTokens == nil || a.MeanTokens == nil:
		d.State, d.Reason = store.ComparisonInsufficient, "missing token usage in a graded cohort"
	default:
		var worse []string
		if *a.SuccessRate < *b.SuccessRate {
			worse = append(worse, "success rate")
		}
		if *a.TargetedRate > *b.TargetedRate {
			worse = append(worse, "targeted failure rate for "+c.Theme)
		}
		if *a.MeanTokens > *b.MeanTokens {
			worse = append(worse, "mean tokens per graded run")
		}
		if len(worse) > 0 {
			d.State, d.Reason = store.ComparisonReverted, "regression in "+strings.Join(worse, ", ")
		} else {
			d.State, d.Reason = store.ComparisonKept, "no metric regressed"
		}
	}
	return d
}

func comparisonEvidence(c *store.ImprovementComparison, d *store.ComparisonEvaluation) string {
	value := func(p *float64, scale float64, suffix string) string {
		if p == nil {
			return "unknown"
		}
		return fmt.Sprintf("%.2f%s", *p*scale, suffix)
	}
	b, a := d.Before, d.After
	return fmt.Sprintf("graded runs %d -> %d (need %d per cohort); success rate %s -> %s; targeted failure rate (%s) %s -> %s; mean tokens per graded run %s -> %s (usage known for %d -> %d)",
		b.Runs, a.Runs, c.Window, value(b.SuccessRate, 100, "%"), value(a.SuccessRate, 100, "%"),
		c.Theme, value(b.TargetedRate, 100, "%"), value(a.TargetedRate, 100, "%"),
		value(b.MeanTokens, 1, ""), value(a.MeanTokens, 1, ""), b.TokenRuns, a.TokenRuns)
}

func (a *App) reconcileImprovementComparisons(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	ids, err := a.Store.UnsettledImprovementComparisonIDs(ctx)
	if err != nil {
		slog.Warn("list pending automatic comparisons", "err", err)
		return
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if err := a.reconcileImprovementComparison(ctx, id); err != nil {
			slog.Warn("reconcile automatic improvement", "proposal", id, "err", err)
		}
	}
}

func (a *App) reconcileImprovementComparison(ctx context.Context, id string) error {
	a.configMu.Lock()
	defer a.configMu.Unlock()
	c, err := a.Store.GetImprovementComparison(ctx, id)
	if err != nil || (c.Evaluation != nil && c.Evaluation.State != store.ComparisonWaiting) {
		return err
	}
	cfg := a.Cfg.Current()
	text, ok := currentTargetText(cfg, c.TargetKind, c.Target)
	at := store.Now()
	candidates, err := a.Store.ComparisonCandidates(ctx, c, at)
	if err != nil {
		return err
	}
	if c.Superseded && c.Evaluation != nil {
		candidates = c.Evaluation.Candidates
	}
	d := evaluateComparison(c, candidates, at)
	if !c.Superseded {
		revs, err := a.Store.ListPromptRevisions(ctx, c.TargetKind, c.Target, 1)
		if err != nil {
			return err
		}
		switch {
		case !ok || text != strings.TrimSpace(c.AfterText) || promptHash(text) != c.AfterHash,
			len(revs) != 0 && (revs[0].ProposalID != id || revs[0].VersionHash != c.AfterHash || revs[0].PrevHash != c.BeforeHash):
			d.State, d.Reason = store.ComparisonSuperseded, "live target no longer matches the tested revision"
		case len(revs) == 0:
			d.State, d.Reason = store.ComparisonInsufficient, "prompt revision for the test is missing"
		}
	}
	if d.State == store.ComparisonWaiting {
		if old := c.Evaluation; old != nil && reflect.DeepEqual(old.Candidates, d.Candidates) {
			return nil
		}
		if err := a.Store.SaveComparisonEvaluation(ctx, c, d, nil, nil, nil); err != nil {
			return err
		}
		slog.Info("automatic improvement awaiting evaluation", "proposal", id, "reason", d.Reason, "evidence", comparisonEvidence(c, d))
		return nil
	}

	p, err := a.Store.GetProposal(ctx, id)
	if err != nil {
		return err
	}
	if c.Projects == nil { // A comparison captured before destinations were frozen.
		intent, err := a.proposalLedgerIntent(ctx, p, c.AfterHash)
		if err != nil {
			return err
		}
		c.Projects = intent.Projects
	}
	set := map[string]string{}
	commit := func(set map[string]string, del []string, revisions []*store.PromptRevision) error {
		status := ""
		if d.State == store.ComparisonKept {
			status = engine.LedgerShipped
		} else if d.State == store.ComparisonReverted {
			status = engine.LedgerReverted
		}
		intent := proposalLedgerIntent{Projects: c.Projects, Entry: engine.LedgerEntry{
			Title: p.Title, Category: "auto-improvement", Status: status, UpdatedAt: d.At,
			Summary: d.Reason, Evidence: fmt.Sprintf("proposal %s: %s", id, comparisonEvidence(c, d)),
		}}
		if err := queueProposalEvent(set, id, d.State, intent); err != nil {
			return err
		}
		return a.Store.SaveComparisonEvaluation(ctx, c, d, set, del, revisions)
	}
	if d.State == store.ComparisonReverted {
		edit, err := buildTargetConfigEdit(cfg, c.TargetKind, c.Target, c.BeforeText)
		if err != nil {
			return err
		}
		if c.BeforeValue != nil {
			var entry map[string]any
			var value any
			if err := errors.Join(yaml.Unmarshal([]byte(edit.YAML), &entry), json.Unmarshal(c.BeforeValue, &value)); err != nil {
				return err
			}
			setField(entry, []string{comparisonField(edit)}, value)
			b, err := yaml.Marshal(entry)
			if err != nil {
				return err
			}
			edit.YAML = string(b)
			if len(entry) == 0 && edit.Section == "settings" {
				edit.YAML = ""
			}
		}
		_, err = a.editConfigLocked(ctx, cfg, false, autoAuthor, d.Reason, id, func(next *config.Config, set map[string]string, del []string, revisions []*store.PromptRevision) error {
			text, ok := currentTargetText(next, c.TargetKind, c.Target)
			if !ok || text != strings.TrimSpace(c.BeforeText) || promptHash(text) != c.BeforeHash {
				return fmt.Errorf("restored prompt does not match recorded baseline")
			}
			del, err := a.updateRestoredPromptMarker(ctx, next, edit, id, set, del)
			if err != nil {
				return err
			}
			return commit(set, del, revisions)
		}, edit)
		if err != nil {
			return err
		}
	} else if err := commit(set, nil, nil); err != nil {
		return err
	}
	slog.Info("automatic improvement evaluated", "proposal", id, "state", d.State, "reason", d.Reason, "evidence", comparisonEvidence(c, d))
	return nil
}

// If GitOps already carried the tested prompt, protect the restored value until
// the files catch up again. Leave protections for other fields untouched.
func (a *App) updateRestoredPromptMarker(ctx context.Context, next *config.Config, edit ConfigEdit, id string, set map[string]string, del []string) ([]string, error) {
	key := kvImpApplied + edit.Section + "/" + edit.Name
	var marker appliedFields
	if raw, err := a.Store.GetKV(ctx, key); err == nil {
		if err := json.Unmarshal([]byte(raw), &marker); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	files, err := a.Store.GetKV(ctx, kvFilesCatalog)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	fileValue, err := comparisonCatalogValue([]byte(files), edit)
	if err != nil {
		return nil, err
	}
	doc, _ := next.Docs()
	value, err := comparisonCatalogValue(doc, edit)
	if err != nil {
		return nil, err
	}
	path := []string{comparisonField(edit)}
	matches := func(p []string) bool { return slices.Equal(p, path) }
	marker.ProposalIDs = slices.DeleteFunc(marker.ProposalIDs, func(p string) bool { return p == id })
	if sameAppliedField(path, value, fileValue) {
		marker.Fields = slices.DeleteFunc(marker.Fields, matches)
		marker.Conflicts = slices.DeleteFunc(marker.Conflicts, matches)
	} else if !slices.ContainsFunc(marker.Fields, matches) {
		marker.Fields = append(marker.Fields, path)
	}
	if len(marker.Fields) == 0 {
		return append(del, key), nil
	}
	set[key] = marker.json()
	return del, nil
}
