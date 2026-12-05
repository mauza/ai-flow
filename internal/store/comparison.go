package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// These tables are additive so older binaries can still open the database.
const comparisonSchema = `
CREATE TABLE IF NOT EXISTS plan_exposures (
 flow_name TEXT NOT NULL,
 flow_version INTEGER NOT NULL,
 version_hash TEXT NOT NULL,
 admitted_at INTEGER NOT NULL,
 PRIMARY KEY (flow_name, flow_version),
 FOREIGN KEY (flow_name, flow_version) REFERENCES flow_versions(name, version) ON DELETE CASCADE
);
CREATE TABLE IF NOT EXISTS run_exposures (
 run_id TEXT NOT NULL,
 target_key TEXT NOT NULL,
 version_hash TEXT NOT NULL,
 admitted_at INTEGER NOT NULL,
 PRIMARY KEY (run_id, target_key),
 FOREIGN KEY (run_id) REFERENCES runs(id) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS run_exposures_target ON run_exposures(target_key, version_hash, admitted_at);
CREATE TABLE IF NOT EXISTS run_first_grades (
 run_id TEXT PRIMARY KEY REFERENCES runs(id) ON DELETE CASCADE,
 grade_id TEXT NOT NULL,
 graded_at INTEGER NOT NULL
);
CREATE TABLE IF NOT EXISTS improvement_comparisons (
 proposal_id TEXT PRIMARY KEY,
 target_key TEXT NOT NULL,
 evidence TEXT NOT NULL,
 superseded INTEGER NOT NULL DEFAULT 0
);
-- superseded: 0 = collecting, 1 = owner edit, 2 = evaluated. Older binaries
-- also exclude evaluated rows from their pending index.
CREATE UNIQUE INDEX IF NOT EXISTS improvement_comparisons_pending ON improvement_comparisons(target_key) WHERE superseded = 0;
`

// PromptExposure identifies the content actually pinned at planning or run
// admission. An absent exposure is different from known empty guidance.
type PromptExposure struct {
	VersionHash string `json:"version_hash"`
	AdmittedAt  int64  `json:"admitted_at"`
}

func (s *Store) PlanExposure(ctx context.Context, name string, version int) (PromptExposure, error) {
	var p PromptExposure
	err := s.db.QueryRowContext(ctx, `SELECT version_hash, admitted_at FROM plan_exposures WHERE flow_name = ? AND flow_version = ?`, name, version).Scan(&p.VersionHash, &p.AdmittedAt)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return p, err
}

// CohortRun is a distinct graded run, ordered by its first qualifying grade.
// GradeID and GradedAt describe the current earliest eligible rubric grade.
// Tokens is nil when usage wasn't observed; a grade can still inform the
// success and targeted-failure comparisons.
type CohortRun struct {
	RunID           string `json:"run_id"`
	GradeID         string `json:"grade_id"`
	GradedAt        int64  `json:"graded_at"`
	AdmittedAt      int64  `json:"admitted_at"`
	Succeeded       bool   `json:"succeeded"`
	TargetedFailure bool   `json:"targeted_failure"`
	Tokens          *int64 `json:"tokens"`
}

type ImprovementComparison struct {
	ProposalID string      `json:"proposal_id"`
	TargetKind string      `json:"target_kind"`
	Target     string      `json:"target"`
	Theme      string      `json:"theme"`
	BeforeText string      `json:"before_text"`
	AfterText  string      `json:"after_text"`
	BeforeHash string      `json:"before_hash"`
	AfterHash  string      `json:"after_hash"`
	AppliedAt  int64       `json:"applied_at"`
	Window     int         `json:"window"`
	Baseline   []CohortRun `json:"baseline"`
	Projects   []string    `json:"projects"`
	// BeforeValue preserves the exact YAML string (including whether it was
	// absent). Nil means this comparison predates exact field capture.
	BeforeValue json.RawMessage       `json:"before_value,omitempty"`
	Evaluation  *ComparisonEvaluation `json:"evaluation,omitempty"`
	Superseded  bool                  `json:"-"`
}

func (c ImprovementComparison) targetKey() string { return c.TargetKind + ":" + c.Target }

const (
	ComparisonWaiting      = "waiting"
	ComparisonInsufficient = "insufficient evidence"
	ComparisonSuperseded   = "superseded"
	ComparisonKept         = "kept"
	ComparisonReverted     = "reverted"
)

type CohortMetrics struct {
	Runs         int      `json:"runs"`
	SuccessRate  *float64 `json:"success_rate"`
	TargetedRate *float64 `json:"targeted_failure_rate"`
	TokenRuns    int      `json:"token_runs"`
	MeanTokens   *float64 `json:"mean_tokens"`
}

type ComparisonEvaluation struct {
	State      string        `json:"state"`
	Reason     string        `json:"reason"`
	At         int64         `json:"at"`
	Before     CohortMetrics `json:"before"`
	After      CohortMetrics `json:"after"`
	Candidates []CohortRun   `json:"candidates"`
}

var (
	ErrComparisonPending = errors.New("target already has a pending automatic comparison")
	ErrComparisonChanged = errors.New("automatic comparison changed before settlement")
)

func (r *Reader) GetImprovementComparison(ctx context.Context, proposalID string) (*ImprovementComparison, error) {
	var raw string
	var superseded bool
	err := r.q.QueryRowContext(ctx, `SELECT evidence, superseded = 1 FROM improvement_comparisons WHERE proposal_id = ?`, proposalID).Scan(&raw, &superseded)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var c ImprovementComparison
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		return nil, err
	}
	c.Superseded = superseded || (c.Evaluation != nil && c.Evaluation.State == ComparisonSuperseded)
	return &c, nil
}

// ComparisonCandidates returns the first N eligible post-edit runs as of the
// read. Even a previously loaded comparison stops admitting runs when superseded.
func (r *Reader) ComparisonCandidates(ctx context.Context, c *ImprovementComparison, through int64) ([]CohortRun, error) {
	if c.Superseded {
		return nil, nil
	}
	return r.cohort(ctx, c, through, true)
}

func (r *Reader) cohort(ctx context.Context, c *ImprovementComparison, through int64, post bool) ([]CohortRun, error) {
	hash, admission, order := c.BeforeHash, "<=", "DESC"
	if post {
		hash, admission, order = c.AfterHash, ">", "ASC"
	}
	args := []any{c.TargetKind, c.Target, c.Theme, c.targetKey(), hash, c.AppliedAt, through}
	var pending string
	if post {
		pending = ` AND EXISTS (SELECT 1 FROM improvement_comparisons WHERE proposal_id = ? AND superseded = 0)`
		args = append(args, c.ProposalID)
	}
	args = append(args, c.Window)
	rows, err := r.q.QueryContext(ctx, fmt.Sprintf(`WITH eligible AS (
   SELECT g.run_id, g.id, g.created_at, e.admitted_at, r.status, CASE WHEN f.tokens > 0 THEN f.tokens END AS tokens,
    MAX(CASE WHEN g.pass = 0 AND g.blame = 'agent' AND g.target_kind = ? AND g.target = ? AND g.theme = ? AND g.theme != '' THEN 1 ELSE 0 END)
     OVER (PARTITION BY g.run_id) AS targeted,
    ROW_NUMBER() OVER (PARTITION BY g.run_id ORDER BY g.created_at, g.id) AS first_grade
   FROM run_exposures e
   JOIN run_facts f USING (run_id)
   JOIN runs r ON r.id = e.run_id
   JOIN run_grades g USING (run_id)
   WHERE e.target_key = ? AND e.version_hash = ? AND e.admitted_at %s ?
    AND r.resumes = 0 AND r.status IN ('succeeded', 'failed') AND f.status = r.status AND f.finished_at >= e.admitted_at
    AND g.disagreed = 0 AND g.created_at >= f.finished_at AND g.created_at <= ?%s
 ) SELECT run_id, id, created_at, admitted_at, status = 'succeeded', targeted, tokens
   FROM eligible LEFT JOIN run_first_grades USING (run_id) WHERE first_grade = 1
   ORDER BY COALESCE(graded_at, created_at) %s, COALESCE(grade_id, id) %s, run_id %s LIMIT ?`, admission, pending, order, order, order), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CohortRun{}
	for rows.Next() {
		var sample CohortRun
		if err := rows.Scan(&sample.RunID, &sample.GradeID, &sample.GradedAt, &sample.AdmittedAt, &sample.Succeeded, &sample.TargetedFailure, &sample.Tokens); err != nil {
			return nil, err
		}
		out = append(out, sample)
	}
	return out, rows.Err()
}

func recordFirstGrade(ctx context.Context, tx *sql.Tx, runID string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO run_first_grades (run_id, grade_id, graded_at)
		SELECT g.run_id, g.id, g.created_at FROM run_grades g JOIN runs r ON r.id = g.run_id
		WHERE g.run_id = ? AND r.resumes = 0 AND r.status IN ('succeeded', 'failed')
		AND r.finished_at > 0 AND g.created_at >= r.finished_at AND g.disagreed = 0
		AND NOT EXISTS (SELECT 1 FROM run_first_grades WHERE run_id = g.run_id)
		ORDER BY g.created_at, g.id LIMIT 1`, runID)
	return err
}

func captureComparison(ctx context.Context, tx *sql.Tx, p *ImprovementProposal, c *ImprovementComparison) error {
	c.ProposalID, c.TargetKind, c.Target, c.Theme = p.ID, p.TargetKind, p.Target, p.Theme
	c.BeforeText, c.AfterText, c.BeforeHash, c.AfterHash, c.AppliedAt = p.BeforeText, p.AfterText, p.BeforeHash, p.AfterHash, p.DecidedAt
	var pending bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM improvement_comparisons WHERE target_key = ? AND superseded = 0)`, c.targetKey()).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return ErrComparisonPending
	}
	var err error
	c.Baseline, err = (&Reader{q: tx}).cohort(ctx, c, c.AppliedAt, false)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(c)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO improvement_comparisons (proposal_id, target_key, evidence) VALUES (?, ?, ?)`, p.ID, c.targetKey(), string(raw))
	return err
}

// UnsettledImprovementComparisonIDs also includes owner-superseded edits that
// have not yet been reported.
func (r *Reader) UnsettledImprovementComparisonIDs(ctx context.Context) ([]string, error) {
	return r.comparisonIDs(ctx, 1)
}

func (r *Reader) PendingImprovementComparisonIDs(ctx context.Context) ([]string, error) {
	return r.comparisonIDs(ctx, 0)
}

func (r *Reader) comparisonIDs(ctx context.Context, maxState int) ([]string, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT proposal_id FROM improvement_comparisons WHERE superseded <= ? ORDER BY proposal_id`, maxState)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// SaveComparisonEvaluation commits the decision, optional restore and revision,
// and reporting intents together. Config writers invalidate the comparison in
// their own transaction, including edits that later return to the same hash.
func (s *Store) SaveComparisonEvaluation(ctx context.Context, c *ImprovementComparison, d *ComparisonEvaluation, set map[string]string, del []string, revisions []*PromptRevision) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if d.State == ComparisonKept || d.State == ComparisonReverted {
		var valid bool
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE((SELECT proposal_id = ? AND version_hash = ? AND prev_hash = ?
			FROM prompt_revisions WHERE target_kind = ? AND target = ? ORDER BY id DESC LIMIT 1), 0)`,
			c.ProposalID, c.AfterHash, c.BeforeHash, c.TargetKind, c.Target).Scan(&valid); err != nil {
			return err
		}
		if !valid {
			return ErrComparisonChanged
		}
	}
	next := *c
	next.Evaluation = d
	raw, err := json.Marshal(next)
	if err != nil {
		return err
	}
	state := 2
	if d.State == ComparisonWaiting {
		state = 0
	}
	res, err := tx.ExecContext(ctx, `UPDATE improvement_comparisons SET evidence = ?, superseded = ? WHERE proposal_id = ? AND superseded = ?`, string(raw), state, c.ProposalID, c.Superseded)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrComparisonChanged
	}
	if err := writeKV(ctx, tx, set, del); err != nil {
		return err
	}
	for _, rev := range revisions {
		if err := addPromptRevision(ctx, tx, rev); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func endComparisons(ctx context.Context, tx *sql.Tx, targets []string, automatic bool) error {
	for _, key := range targets {
		res, err := tx.ExecContext(ctx, `UPDATE improvement_comparisons SET superseded = 1 WHERE target_key = ? AND superseded = 0`, key)
		if err != nil {
			return err
		}
		if automatic {
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n > 0 {
				return ErrComparisonPending
			} // caller rolls back
		}
	}
	return nil
}
