package engine

import (
	"context"
	"strings"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/resolve"
)

// ModelSelectionError means the harness does not support a resolved model or effort.
type ModelSelectionError struct {
	Issues []resolve.Issue
}

func (err *ModelSelectionError) Error() string {
	msgs := make([]string, 0, len(err.Issues))
	for _, issue := range err.Issues {
		msgs = append(msgs, issue.String())
	}
	return "invalid model selection: " + strings.Join(msgs, "; ")
}

func (e *Engine) validateModelSelections(res *resolve.Resolved, cfg *config.Config) error {
	if issues := resolve.ModelSelectionIssues(res, cfg, e.selections); len(issues) > 0 {
		return &ModelSelectionError{Issues: issues}
	}
	return nil
}

// admitRunModels distinguishes invalid configuration from temporary quota holds.
func (e *Engine) admitRunModels(res *resolve.Resolved, cfg *config.Config) (bool, error) {
	if err := e.validateModelSelections(res, cfg); err != nil {
		return false, err
	}
	issues, changed := resolve.AdmitModels(res, cfg, e.unavailable)
	if len(issues) > 0 {
		return false, &QuotaHoldError{Issues: issues}
	}
	if changed {
		return true, e.validateModelSelections(res, cfg)
	}
	return false, nil
}

// CheckRunModelSelections checks the latest saved flow against cached harness
// capabilities, without creating a run, probing the provider, or checking quota.
func (e *Engine) CheckRunModelSelections(ctx context.Context, flowName string) error {
	if e.selections == nil {
		return nil
	}
	fv, err := e.store.GetFlow(ctx, flowName, 0)
	if err != nil {
		return err
	}
	cfg := e.cfg.Current()
	res, err := resolveVersion(fv, cfg)
	if err != nil {
		return err
	}
	return e.validateModelSelections(res, cfg)
}
