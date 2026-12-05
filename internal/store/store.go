// Package store persists tasks, flow versions, runs and node visits in SQLite.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

var ErrNotFound = errors.New("not found")

type Store struct {
	Reader
	db *sql.DB
}

// Reader exposes the queries shared by the store and a read snapshot.
type Reader struct {
	q interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}
}

const schema = `
CREATE TABLE IF NOT EXISTS tasks (
	id TEXT PRIMARY KEY,
	source TEXT NOT NULL,
	external_id TEXT NOT NULL DEFAULT '',
	identifier TEXT NOT NULL DEFAULT '',
	title TEXT NOT NULL,
	body TEXT NOT NULL DEFAULT '',
	url TEXT NOT NULL DEFAULT '',
	project TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	flow_name TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	updated_at INTEGER NOT NULL
);
CREATE UNIQUE INDEX IF NOT EXISTS tasks_external ON tasks(source, external_id) WHERE external_id != '';

CREATE TABLE IF NOT EXISTS flow_versions (
	name TEXT NOT NULL,
	version INTEGER NOT NULL,
	yaml TEXT NOT NULL,
	project TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL DEFAULT '',
	created_by TEXT NOT NULL DEFAULT '',
	note TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL,
	PRIMARY KEY (name, version)
);

CREATE TABLE IF NOT EXISTS runs (
	id TEXT PRIMARY KEY,
	flow_name TEXT NOT NULL,
	flow_version INTEGER NOT NULL,
	task_id TEXT NOT NULL DEFAULT '',
	project TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL,
	current_node TEXT NOT NULL DEFAULT '',
	branch TEXT NOT NULL DEFAULT '',
	base TEXT NOT NULL DEFAULT '',
	pr_url TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	diff TEXT NOT NULL DEFAULT '{}',
	cost_usd REAL NOT NULL DEFAULT 0,
	tokens INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	started_at INTEGER NOT NULL DEFAULT 0,
	finished_at INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS runs_status ON runs(status);

CREATE TABLE IF NOT EXISTS visits (
	run_id TEXT NOT NULL,
	seq INTEGER NOT NULL,
	node TEXT NOT NULL,
	visit INTEGER NOT NULL,
	type TEXT NOT NULL,
	status TEXT NOT NULL,
	outcome TEXT NOT NULL DEFAULT '',
	outputs TEXT NOT NULL DEFAULT '{}',
	summary TEXT NOT NULL DEFAULT '',
	error TEXT NOT NULL DEFAULT '',
	prompt TEXT NOT NULL DEFAULT '',
	job_name TEXT NOT NULL DEFAULT '',
	model TEXT NOT NULL DEFAULT '',
	tokens_in INTEGER NOT NULL DEFAULT 0,
	tokens_out INTEGER NOT NULL DEFAULT 0,
	cost_usd REAL NOT NULL DEFAULT 0,
	llm_calls INTEGER NOT NULL DEFAULT 0,
	transcript_key TEXT NOT NULL DEFAULT '',
	log_tail TEXT NOT NULL DEFAULT '',
	commit_sha TEXT NOT NULL DEFAULT '',
	progress TEXT NOT NULL DEFAULT '',
	decided_by TEXT NOT NULL DEFAULT '',
	deadline INTEGER NOT NULL DEFAULT 0,
	created_at INTEGER NOT NULL,
	started_at INTEGER NOT NULL DEFAULT 0,
	finished_at INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (run_id, seq)
);

CREATE TABLE IF NOT EXISTS events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	run_id TEXT NOT NULL DEFAULT '',
	task_id TEXT NOT NULL DEFAULT '',
	flow_name TEXT NOT NULL DEFAULT '',
	node TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	message TEXT NOT NULL,
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS events_run ON events(run_id);
CREATE INDEX IF NOT EXISTS events_flow ON events(flow_name);

CREATE TABLE IF NOT EXISTS chat (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	flow_name TEXT NOT NULL,
	role TEXT NOT NULL,
	content TEXT NOT NULL,
	yaml TEXT NOT NULL DEFAULT '',
	created_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS chat_flow ON chat(flow_name);

CREATE TABLE IF NOT EXISTS kv (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
CREATE TABLE IF NOT EXISTS run_finishes (
 run_id TEXT NOT NULL,
 generation INTEGER NOT NULL,
 project TEXT NOT NULL,
 outcome TEXT NOT NULL CHECK(outcome IN ('succeeded','failed','canceled')),
 cause TEXT NOT NULL CHECK(cause IN ('none','limit','harness','validation','ci','review','deploy','other')),
 PRIMARY KEY(run_id, generation)
);
CREATE TABLE IF NOT EXISTS project_run_tokens (
 project TEXT PRIMARY KEY,
 gross INTEGER NOT NULL,
 uncached INTEGER NOT NULL
);

`

func Open(path string) (*Store, error) {
	// EXCLUSIVE before WAL: SQLite then keeps the WAL index in heap memory
	// instead of an mmapped -shm file, which is what makes WAL unsafe on NFS,
	// and the held file lock keeps a second control plane from writing.
	// Only the server opens this file, over a single connection.
	db, err := sql.Open("sqlite", path+"?_pragma=locking_mode(EXCLUSIVE)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(on)")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1) // SQLite: one writer; keeps busy errors away
	if _, err := db.Exec(schema + comparisonSchema); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	if err := seedRunMetrics(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("seed run metrics: %w", err)
	}

	return &Store{Reader: Reader{q: db}, db: db}, nil
}

func (s *Store) Close() error { return s.db.Close() }

// Ping checks that SQLite can execute a query, including after startup.
func (s *Store) Ping(ctx context.Context) error {
	var one int
	return s.db.QueryRowContext(ctx, `SELECT 1`).Scan(&one)
}

func now() int64 { return time.Now().UnixMilli() }

// ---- tasks ----

const (
	TaskNew        = "new"
	TaskPlanning   = "planning"
	TaskPlanFailed = "plan_failed"
	TaskFlowReady  = "flow_ready"
	TaskRunning    = "running"
	TaskSucceeded  = "succeeded"
	TaskFailed     = "failed"
)

type Task struct {
	ID         string `json:"id"`
	Source     string `json:"source"`
	ExternalID string `json:"external_id,omitempty"`
	Identifier string `json:"identifier,omitempty"`
	Title      string `json:"title"`
	Body       string `json:"body"`
	URL        string `json:"url,omitempty"`
	Project    string `json:"project"`
	Status     string `json:"status"`
	FlowName   string `json:"flow_name,omitempty"`
	Error      string `json:"error,omitempty"`
	CreatedAt  int64  `json:"created_at"`
	UpdatedAt  int64  `json:"updated_at"`
}

const taskCols = `id, source, external_id, identifier, title, body, url, project, status, flow_name, error, created_at, updated_at`

func scanTask(row interface{ Scan(...any) error }) (*Task, error) {
	var t Task
	err := row.Scan(&t.ID, &t.Source, &t.ExternalID, &t.Identifier, &t.Title, &t.Body, &t.URL, &t.Project, &t.Status, &t.FlowName, &t.Error, &t.CreatedAt, &t.UpdatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &t, err
}

func (s *Store) CreateTask(ctx context.Context, t *Task) error {
	t.CreatedAt, t.UpdatedAt = now(), now()
	if t.Status == "" {
		t.Status = TaskNew
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO tasks (`+taskCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		t.ID, t.Source, t.ExternalID, t.Identifier, t.Title, t.Body, t.URL, t.Project, t.Status, t.FlowName, t.Error, t.CreatedAt, t.UpdatedAt)
	return err
}

func (s *Store) GetTask(ctx context.Context, id string) (*Task, error) {
	return scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, id))
}

func (s *Store) TaskByExternal(ctx context.Context, source, externalID string) (*Task, error) {
	return scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE source = ? AND external_id = ?`, source, externalID))
}

func (s *Store) ListTasks(ctx context.Context) ([]*Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+taskCols+` FROM tasks ORDER BY updated_at DESC LIMIT 500`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Task
	for rows.Next() {
		t, err := scanTask(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UpdateTask(ctx context.Context, id string, fields map[string]any) error {
	return s.update(ctx, "tasks", "id = ?", []any{id}, fields, true)
}

func (s *Store) DeleteTask(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM tasks WHERE id = ?`, id)
	return err
}

// ---- flows ----

type FlowVersion struct {
	Name         string          `json:"name"`
	Version      int             `json:"version"`
	YAML         string          `json:"yaml"`
	Project      string          `json:"project,omitempty"`
	TaskID       string          `json:"task_id,omitempty"`
	CreatedBy    string          `json:"created_by,omitempty"`
	Note         string          `json:"note,omitempty"`
	CreatedAt    int64           `json:"created_at"`
	PlanExposure *PromptExposure `json:"-"`
}

// SaveFlow stores yaml as the next version of name and returns that version.
func (s *Store) SaveFlow(ctx context.Context, fv *FlowVersion) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	var v int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(version),0) FROM flow_versions WHERE name = ?`, fv.Name).Scan(&v); err != nil {
		return 0, err
	}
	fv.Version, fv.CreatedAt = v+1, now()
	_, err = tx.ExecContext(ctx, `INSERT INTO flow_versions (name, version, yaml, project, task_id, created_by, note, created_at) VALUES (?,?,?,?,?,?,?,?)`,
		fv.Name, fv.Version, fv.YAML, fv.Project, fv.TaskID, fv.CreatedBy, fv.Note, fv.CreatedAt)
	if err != nil {
		return 0, err
	}
	if p := fv.PlanExposure; p != nil {
		if _, err := tx.ExecContext(ctx, `INSERT INTO plan_exposures (flow_name, flow_version, version_hash, admitted_at) VALUES (?, ?, ?, ?)`, fv.Name, fv.Version, p.VersionHash, p.AdmittedAt); err != nil {
			return 0, err
		}
	}
	return fv.Version, tx.Commit()
}

const flowCols = `name, version, yaml, project, task_id, created_by, note, created_at`

func scanFlow(row interface{ Scan(...any) error }) (*FlowVersion, error) {
	var f FlowVersion
	err := row.Scan(&f.Name, &f.Version, &f.YAML, &f.Project, &f.TaskID, &f.CreatedBy, &f.Note, &f.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return &f, err
}

// GetFlow returns a version; version 0 means latest.
func (r *Reader) GetFlow(ctx context.Context, name string, version int) (*FlowVersion, error) {
	if version == 0 {
		return scanFlow(r.q.QueryRowContext(ctx, `SELECT `+flowCols+` FROM flow_versions WHERE name = ? ORDER BY version DESC LIMIT 1`, name))
	}
	return scanFlow(r.q.QueryRowContext(ctx, `SELECT `+flowCols+` FROM flow_versions WHERE name = ? AND version = ?`, name, version))
}

func (s *Store) FlowVersions(ctx context.Context, name string) ([]*FlowVersion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name, version, '', project, task_id, created_by, note, created_at FROM flow_versions WHERE name = ? ORDER BY version DESC`, name)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*FlowVersion
	for rows.Next() {
		f, err := scanFlow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ListFlows returns the latest version of every flow (without yaml).
func (s *Store) ListFlows(ctx context.Context) ([]*FlowVersion, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT f.name, f.version, '', f.project, f.task_id, f.created_by, f.note, f.created_at
		FROM flow_versions f JOIN (SELECT name, MAX(version) v FROM flow_versions GROUP BY name) m
		ON f.name = m.name AND f.version = m.v ORDER BY f.created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*FlowVersion
	for rows.Next() {
		f, err := scanFlow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (s *Store) FlowExists(ctx context.Context, name string) (bool, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM flow_versions WHERE name = ?`, name).Scan(&n)
	return n > 0, err
}

// ---- runs ----

const (
	RunQueued    = "queued"
	RunRunning   = "running"
	RunWaiting   = "waiting" // a gate needs a human
	RunSucceeded = "succeeded"
	RunFailed    = "failed"
	RunCanceled  = "canceled"
)

func RunDone(status string) bool {
	return status == RunSucceeded || status == RunFailed || status == RunCanceled
}

type Run struct {
	ID             string          `json:"id"`
	FlowName       string          `json:"flow_name"`
	FlowVersion    int             `json:"flow_version"`
	TaskID         string          `json:"task_id,omitempty"`
	Project        string          `json:"project,omitempty"`
	Status         string          `json:"status"`
	CurrentNode    string          `json:"current_node,omitempty"`
	Branch         string          `json:"branch"`
	Base           string          `json:"base"`
	PRURL          string          `json:"pr_url,omitempty"`
	Error          string          `json:"error,omitempty"`
	Diff           json.RawMessage `json:"diff"`
	CostUSD        float64         `json:"cost_usd"`
	Tokens         int64           `json:"tokens"`
	CreatedAt      int64           `json:"created_at"`
	StartedAt      int64           `json:"started_at,omitempty"`
	FinishedAt     int64           `json:"finished_at,omitempty"`
	Snapshot       json.RawMessage `json:"-"`                         // versioned, non-secret execution settings
	ResumeSeq      int             `json:"resume_seq,omitempty"`      // last visit before the latest resume
	Resumes        int             `json:"resumes,omitempty"`         // how many times a human resumed the run
	ResumeNote     string          `json:"resume_note,omitempty"`     // the latest resume's note
	PauseRequested bool            `json:"pause_requested,omitempty"` // human asked to pause after the current step
	SteerNote      string          `json:"steer_note,omitempty"`      // latest mid-flight human steering note
	SteerSeq       int             `json:"steer_seq,omitempty"`       // last visit seq when steer_note was recorded
	ExtraVisits    int             `json:"extra_visits,omitempty"`    // extra loop rounds granted by a human at a gate
	TerminalCause  string          `json:"terminal_cause,omitempty"`  // empty until finished, or on legacy rows
}

const runCols = `id, flow_name, flow_version, task_id, project, status, current_node, branch, base, pr_url, error, diff, cost_usd, tokens, created_at, started_at, finished_at, snapshot, resume_seq, resumes, resume_note, pause_requested, steer_note, steer_seq, extra_visits, terminal_cause`

func scanRun(row interface{ Scan(...any) error }) (*Run, error) {
	var r Run
	var diff, snapshot string
	var pauseInt int
	err := row.Scan(&r.ID, &r.FlowName, &r.FlowVersion, &r.TaskID, &r.Project, &r.Status, &r.CurrentNode, &r.Branch, &r.Base, &r.PRURL, &r.Error, &diff, &r.CostUSD, &r.Tokens, &r.CreatedAt, &r.StartedAt, &r.FinishedAt, &snapshot, &r.ResumeSeq, &r.Resumes, &r.ResumeNote, &pauseInt, &r.SteerNote, &r.SteerSeq, &r.ExtraVisits, &r.TerminalCause)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	r.PauseRequested = pauseInt != 0
	r.Diff = json.RawMessage(diff)
	r.Snapshot = json.RawMessage(snapshot)
	return &r, err
}

func (s *Store) CreateRun(ctx context.Context, r *Run) error {
	r.CreatedAt = now()
	if len(r.Diff) == 0 {
		r.Diff = json.RawMessage("{}")
	}
	pauseInt := 0
	if r.PauseRequested {
		pauseInt = 1
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO runs (`+runCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.FlowName, r.FlowVersion, r.TaskID, r.Project, r.Status, r.CurrentNode, r.Branch, r.Base, r.PRURL, r.Error, string(r.Diff), r.CostUSD, r.Tokens, r.CreatedAt, r.StartedAt, r.FinishedAt, string(r.Snapshot), r.ResumeSeq, r.Resumes, r.ResumeNote, pauseInt, r.SteerNote, r.SteerSeq, r.ExtraVisits, r.TerminalCause)
	return err
}

func (s *Store) GetRun(ctx context.Context, id string) (*Run, error) {
	return scanRun(s.db.QueryRowContext(ctx, `SELECT `+runCols+` FROM runs WHERE id = ?`, id))
}

type RunFilter struct {
	Statuses []string
	FlowName string
	TaskID   string
	Project  string
	Limit    int
	Offset   int
	// FinishedTo, when set, keeps runs that finished in [FinishedFrom, FinishedTo) (ms).
	FinishedFrom, FinishedTo int64
}

func (r *Reader) ListRuns(ctx context.Context, f RunFilter) ([]*Run, error) {
	var where []string
	var args []any
	if len(f.Statuses) > 0 {
		where = append(where, "status IN ("+strings.TrimSuffix(strings.Repeat("?,", len(f.Statuses)), ",")+")")
		for _, st := range f.Statuses {
			args = append(args, st)
		}
	}
	if f.FlowName != "" {
		where = append(where, "flow_name = ?")
		args = append(args, f.FlowName)
	}
	if f.TaskID != "" {
		where = append(where, "task_id = ?")
		args = append(args, f.TaskID)
	}
	if f.Project != "" {
		where = append(where, "project = ?")
		args = append(args, f.Project)
	}
	if f.FinishedTo > 0 {
		where = append(where, "finished_at > 0 AND finished_at >= ? AND finished_at < ?")
		args = append(args, f.FinishedFrom, f.FinishedTo)
	}
	q := `SELECT ` + runCols + ` FROM runs`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	if f.Limit == 0 {
		f.Limit = 200
	}
	q += fmt.Sprintf(" ORDER BY created_at DESC, rowid DESC LIMIT %d OFFSET %d", f.Limit, f.Offset)
	rows, err := r.q.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Run
	for rows.Next() {
		r, err := scanRun(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) UpdateRun(ctx context.Context, id string, fields map[string]any) error {
	return s.update(ctx, "runs", "id = ?", []any{id}, fields, false)
}

// ---- visits ----

const (
	VisitPending   = "pending"
	VisitRunning   = "running"
	VisitWaiting   = "waiting"
	VisitSucceeded = "succeeded"
	VisitError     = "error"
	VisitCanceled  = "canceled"
)

type Visit struct {
	RunID         string          `json:"run_id"`
	Seq           int             `json:"seq"`
	Node          string          `json:"node"`
	Visit         int             `json:"visit"`
	Type          string          `json:"type"`
	Status        string          `json:"status"`
	Outcome       string          `json:"outcome,omitempty"`
	Outputs       json.RawMessage `json:"outputs"`
	Summary       string          `json:"summary,omitempty"`
	Error         string          `json:"error,omitempty"`
	Prompt        string          `json:"prompt,omitempty"`
	JobName       string          `json:"job_name,omitempty"`
	LaunchState   string          `json:"-"`
	Model         string          `json:"model,omitempty"`
	TokensIn      int64           `json:"tokens_in"`
	TokensOut     int64           `json:"tokens_out"`
	TokensCached  int64           `json:"tokens_cached"` // prompt tokens served from the upstream's cache
	CostUSD       float64         `json:"cost_usd"`
	LLMCalls      int64           `json:"llm_calls"`
	TranscriptKey string          `json:"transcript_key,omitempty"`
	LogTail       string          `json:"log_tail,omitempty"`
	CommitSHA     string          `json:"commit_sha,omitempty"`
	Progress      string          `json:"progress,omitempty"`
	DecidedBy     string          `json:"decided_by,omitempty"`
	Deadline      int64           `json:"deadline,omitempty"`
	CreatedAt     int64           `json:"created_at"`
	StartedAt     int64           `json:"started_at,omitempty"`
	FinishedAt    int64           `json:"finished_at,omitempty"`
	ForkSeq       int             `json:"fork_seq,omitempty"` // the parallel visit this branch visit belongs to; 0 = main path
	Lane          string          `json:"lane,omitempty"`     // the branch (its first node)
}

const visitCols = `run_id, seq, node, visit, type, status, outcome, outputs, summary, error, prompt, job_name, model, tokens_in, tokens_out, cost_usd, llm_calls, transcript_key, log_tail, commit_sha, progress, decided_by, deadline, created_at, started_at, finished_at, launch_state, fork_seq, lane, tokens_cached`

func scanVisit(row interface{ Scan(...any) error }) (*Visit, error) {
	var v Visit
	var outputs string
	err := row.Scan(&v.RunID, &v.Seq, &v.Node, &v.Visit, &v.Type, &v.Status, &v.Outcome, &outputs, &v.Summary, &v.Error, &v.Prompt, &v.JobName, &v.Model,
		&v.TokensIn, &v.TokensOut, &v.CostUSD, &v.LLMCalls, &v.TranscriptKey, &v.LogTail, &v.CommitSHA, &v.Progress, &v.DecidedBy, &v.Deadline, &v.CreatedAt, &v.StartedAt, &v.FinishedAt, &v.LaunchState, &v.ForkSeq, &v.Lane, &v.TokensCached)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	v.Outputs = json.RawMessage(outputs)
	return &v, err
}

// AddVisit appends the next visit of node on the run's main path and returns it.
func (s *Store) AddVisit(ctx context.Context, runID, node, typ string) (*Visit, error) {
	return s.addVisit(ctx, runID, node, typ, 0, "")
}

// AddLaneVisit appends the next visit of node inside a parallel branch. The
// run's current node stays the parallel node.
func (s *Store) AddLaneVisit(ctx context.Context, runID, node, typ string, forkSeq int, lane string) (*Visit, error) {
	return s.addVisit(ctx, runID, node, typ, forkSeq, lane)
}

func (s *Store) addVisit(ctx context.Context, runID, node, typ string, forkSeq int, lane string) (*Visit, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var seq, visit int
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM visits WHERE run_id = ?`, runID).Scan(&seq); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM visits WHERE run_id = ? AND node = ?`, runID, node).Scan(&visit); err != nil {
		return nil, err
	}
	v := &Visit{RunID: runID, Seq: seq + 1, Node: node, Visit: visit + 1, Type: typ, Status: VisitPending, Outputs: json.RawMessage("{}"), CreatedAt: now(), ForkSeq: forkSeq, Lane: lane}
	_, err = tx.ExecContext(ctx, `INSERT INTO visits (run_id, seq, node, visit, type, status, outputs, created_at, fork_seq, lane) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		v.RunID, v.Seq, v.Node, v.Visit, v.Type, v.Status, "{}", v.CreatedAt, v.ForkSeq, v.Lane)
	if err != nil {
		return nil, err
	}
	if forkSeq == 0 {
		// The visit and the run's pointer must become visible together. A pending
		// visit is durable work for the engine, including after a process crash.
		if err := update(ctx, tx, "runs", "id = ?", []any{runID}, map[string]any{"current_node": node, "status": RunRunning}, false); err != nil {
			return nil, err
		}
	}
	return v, tx.Commit()
}

func (s *Store) GetVisit(ctx context.Context, runID string, seq int) (*Visit, error) {
	return scanVisit(s.db.QueryRowContext(ctx, `SELECT `+visitCols+` FROM visits WHERE run_id = ? AND seq = ?`, runID, seq))
}

func (r *Reader) Visits(ctx context.Context, runID string) ([]*Visit, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT `+visitCols+` FROM visits WHERE run_id = ? ORDER BY seq`, runID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Visit
	for rows.Next() {
		v, err := scanVisit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// LastVisit returns the run's most recent visit on its main path (not inside
// a parallel branch), or ErrNotFound.
func (s *Store) LastVisit(ctx context.Context, runID string) (*Visit, error) {
	return scanVisit(s.db.QueryRowContext(ctx, `SELECT `+visitCols+` FROM visits WHERE run_id = ? AND fork_seq = 0 ORDER BY seq DESC LIMIT 1`, runID))
}

// LaneHead returns the most recent visit in branch lane of the parallel visit
// forkSeq, or ErrNotFound when the branch has not started.
func (s *Store) LaneHead(ctx context.Context, runID string, forkSeq int, lane string) (*Visit, error) {
	return scanVisit(s.db.QueryRowContext(ctx, `SELECT `+visitCols+` FROM visits WHERE run_id = ? AND fork_seq = ? AND lane = ? ORDER BY seq DESC LIMIT 1`, runID, forkSeq, lane))
}

// ActiveVisits returns the run's unfinished visits, on every path.
func (s *Store) ActiveVisits(ctx context.Context, runID string) ([]*Visit, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+visitCols+` FROM visits WHERE run_id = ? AND status IN (?,?,?) ORDER BY seq`, runID, VisitPending, VisitRunning, VisitWaiting)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Visit
	for rows.Next() {
		v, err := scanVisit(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Store) UpdateVisit(ctx context.Context, runID string, seq int, fields map[string]any) error {
	return s.update(ctx, "visits", "run_id = ? AND seq = ?", []any{runID, seq}, fields, false)
}

// UpdateVisitIf updates a visit only while its status is one of statuses.
// It reports whether the update happened.
func (s *Store) UpdateVisitIf(ctx context.Context, runID string, seq int, statuses []string, fields map[string]any) (bool, error) {
	where := "run_id = ? AND seq = ? AND status IN (" + strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",") + ")"
	args := []any{runID, seq}
	for _, st := range statuses {
		args = append(args, st)
	}
	err := s.update(ctx, "visits", where, args, fields, false)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// BudgetTokens is what a run's token budget counts: output and uncached prompt
// tokens since the latest resume, which opens a fresh budget window.
func (s *Store) BudgetTokens(ctx context.Context, r *Run) (int64, error) {
	var n int64
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(MAX(tokens_in - tokens_cached, 0) + tokens_out), 0) FROM visits WHERE run_id = ? AND seq > ?`, r.ID, r.ResumeSeq).Scan(&n)
	return n, err
}

// AddUsage adds LLM usage to a visit and its run.
func (s *Store) AddUsage(ctx context.Context, runID string, seq int, model string, in, out, cached int64, cost float64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE visits SET tokens_in = tokens_in + ?, tokens_out = tokens_out + ?, tokens_cached = tokens_cached + ?, cost_usd = cost_usd + ?, llm_calls = llm_calls + 1, model = ? WHERE run_id = ? AND seq = ?`,
		in, out, cached, cost, model, runID, seq)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	result, err = tx.ExecContext(ctx, `UPDATE runs SET tokens = tokens + ?, cost_usd = cost_usd + ? WHERE id = ?`, in+out, cost, runID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO project_run_tokens(project,gross,uncached)
 SELECT project,?,? FROM runs WHERE id = ?
 ON CONFLICT(project) DO UPDATE SET gross = gross + excluded.gross, uncached = uncached + excluded.uncached`, in+out, max(in-cached, 0)+out, runID); err != nil {
		return err
	}

	if model != "" && (in > 0 || out > 0) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO llm_usage (ts, model, tokens_in, tokens_out, tokens_cached, calls, source) VALUES (?,?,?,?,?,1,'visit')`,
			now(), model, in, out, cached); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ModelUsage aggregates recorded token consumption for one catalog model.
type ModelUsage struct {
	TokensIn     int64
	TokensOut    int64
	TokensCached int64
	Calls        int64
}

// Uncached returns output tokens plus prompt tokens not served from cache.
func (u ModelUsage) Uncached() int64 {
	prompt := u.TokensIn - u.TokensCached
	if prompt < 0 {
		prompt = 0
	}
	return prompt + u.TokensOut
}

// RecordLLMUsage records a control-plane LLM call (planner, grader, map hone)
// in the rolling usage ledger so 5h/weekly token totals include it alongside runs.
func (s *Store) RecordLLMUsage(ctx context.Context, model string, in, out, cached int64, source string) error {
	if model == "" || (in <= 0 && out <= 0) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO llm_usage (ts, model, tokens_in, tokens_out, tokens_cached, calls, source) VALUES (?,?,?,?,?,1,?)`,
		now(), model, in, out, cached, source)
	return err
}

// ModelUsageSince returns per-model token totals recorded at or after sinceMS.
func (s *Store) ModelUsageSince(ctx context.Context, sinceMS int64) (map[string]ModelUsage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT model, COALESCE(SUM(tokens_in),0), COALESCE(SUM(tokens_out),0), COALESCE(SUM(tokens_cached),0), COALESCE(SUM(calls),0)
		FROM llm_usage WHERE ts >= ? GROUP BY model`, sinceMS)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ModelUsage{}
	for rows.Next() {
		var model string
		var u ModelUsage
		if err := rows.Scan(&model, &u.TokensIn, &u.TokensOut, &u.TokensCached, &u.Calls); err != nil {
			return nil, err
		}
		out[model] = u
	}
	return out, rows.Err()
}

// PruneLLMUsage deletes rolling usage entries older than beforeMS.
func (s *Store) PruneLLMUsage(ctx context.Context, beforeMS int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM llm_usage WHERE ts < ?`, beforeMS)
	return err
}

// ---- events ----

type Event struct {
	ID        int64  `json:"id"`
	RunID     string `json:"run_id,omitempty"`
	TaskID    string `json:"task_id,omitempty"`
	FlowName  string `json:"flow_name,omitempty"`
	Node      string `json:"node,omitempty"`
	Kind      string `json:"kind"`
	Message   string `json:"message"`
	CreatedAt int64  `json:"created_at"`
}

func (s *Store) AddEvent(ctx context.Context, e *Event) error {
	e.CreatedAt = now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO events (run_id, task_id, flow_name, node, kind, message, created_at) VALUES (?,?,?,?,?,?,?)`,
		e.RunID, e.TaskID, e.FlowName, e.Node, e.Kind, e.Message, e.CreatedAt)
	if err != nil {
		return err
	}
	e.ID, _ = res.LastInsertId()
	return nil
}

func (s *Store) Events(ctx context.Context, column, value string, limit int) ([]*Event, error) {
	switch column {
	case "run_id", "task_id", "flow_name":
	default:
		return nil, fmt.Errorf("bad column %q", column)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id, run_id, task_id, flow_name, node, kind, message, created_at FROM events WHERE `+column+` = ? ORDER BY id DESC LIMIT ?`, value, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Event
	for rows.Next() {
		var e Event
		if err := rows.Scan(&e.ID, &e.RunID, &e.TaskID, &e.FlowName, &e.Node, &e.Kind, &e.Message, &e.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &e)
	}
	return out, rows.Err()
}

// ---- chat ----

type ChatMessage struct {
	ID        int64  `json:"id"`
	FlowName  string `json:"flow_name"`
	Role      string `json:"role"` // user | assistant | system
	Content   string `json:"content"`
	YAML      string `json:"yaml,omitempty"`
	CreatedAt int64  `json:"created_at"`
}

func (s *Store) AddChat(ctx context.Context, m *ChatMessage) error {
	m.CreatedAt = now()
	res, err := s.db.ExecContext(ctx, `INSERT INTO chat (flow_name, role, content, yaml, created_at) VALUES (?,?,?,?,?)`, m.FlowName, m.Role, m.Content, m.YAML, m.CreatedAt)
	if err != nil {
		return err
	}
	m.ID, _ = res.LastInsertId()
	return nil
}

func (s *Store) Chat(ctx context.Context, flowName string) ([]*ChatMessage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, flow_name, role, content, yaml, created_at FROM chat WHERE flow_name = ? ORDER BY id`, flowName)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ChatMessage
	for rows.Next() {
		var m ChatMessage
		if err := rows.Scan(&m.ID, &m.FlowName, &m.Role, &m.Content, &m.YAML, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &m)
	}
	return out, rows.Err()
}

// ---- kv ----

func (r *Reader) GetKV(ctx context.Context, key string) (string, error) {
	var v string
	err := r.q.QueryRowContext(ctx, `SELECT value FROM kv WHERE key = ?`, key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return v, err
}

func (s *Store) SetKV(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}

// ListKV returns every key with the prefix and its value.
func (r *Reader) ListKV(ctx context.Context, prefix string) (map[string]string, error) {
	rows, err := r.q.QueryContext(ctx, `SELECT key, value FROM kv WHERE substr(key, 1, ?) = ?`, len(prefix), prefix)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		if err := rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, rows.Err()
}

// WriteKV sets and deletes keys in one transaction.
func (s *Store) WriteKV(ctx context.Context, set map[string]string, del []string, supersedeTargets ...string) error {
	return s.WriteConfig(ctx, set, del, supersedeTargets, nil)
}

func (s *Store) WriteConfig(ctx context.Context, set map[string]string, del, supersedeTargets []string, revisions []*PromptRevision) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := endComparisons(ctx, tx, supersedeTargets, false); err != nil {
		return err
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

func writeKV(ctx context.Context, tx *sql.Tx, set map[string]string, del []string) error {
	for k, v := range set {
		if _, err := tx.ExecContext(ctx, `INSERT INTO kv (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, k, v); err != nil {
			return err
		}
	}
	for _, k := range del {
		if _, err := tx.ExecContext(ctx, `DELETE FROM kv WHERE key = ?`, k); err != nil {
			return err
		}
	}
	return nil
}

// ---- helpers ----

func (s *Store) update(ctx context.Context, table, where string, whereArgs []any, fields map[string]any, touch bool) error {
	return update(ctx, s.db, table, where, whereArgs, fields, touch)
}

type executor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}

func update(ctx context.Context, db executor, table, where string, whereArgs []any, fields map[string]any, touch bool) error {
	if len(fields) == 0 {
		return nil
	}
	var sets []string
	var args []any
	for k, v := range fields {
		if !validColumn(k) {
			return fmt.Errorf("bad column %q", k)
		}
		if raw, ok := v.(json.RawMessage); ok {
			v = string(raw)
		}
		sets = append(sets, k+" = ?")
		args = append(args, v)
	}
	if touch {
		sets = append(sets, "updated_at = ?")
		args = append(args, now())
	}
	args = append(args, whereArgs...)
	res, err := db.ExecContext(ctx, fmt.Sprintf("UPDATE %s SET %s WHERE %s", table, strings.Join(sets, ", "), where), args...)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func validColumn(c string) bool {
	for _, r := range c {
		if !(r == '_' || (r >= 'a' && r <= 'z')) {
			return false
		}
	}
	return c != ""
}

// Now is exposed for callers that stamp times consistently with the store.
func Now() int64 { return now() }
