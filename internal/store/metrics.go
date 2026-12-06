package store

import (
	"context"
	"database/sql"
)

// Count the first committed start and finish of each visit. These timestamps
// cover broker updates and bulk cancellation as well as engine transitions.
// The totals survive flow deletion and do not increment on transition replay.
const visitMetricsSchema = `
CREATE TABLE IF NOT EXISTS project_visit_counts (
 project TEXT PRIMARY KEY,
 started INTEGER NOT NULL,
 finished INTEGER NOT NULL
);
CREATE TRIGGER IF NOT EXISTS count_visit_progress
AFTER UPDATE OF started_at, finished_at ON visits
WHEN (OLD.started_at = 0 AND NEW.started_at > 0)
  OR (OLD.finished_at = 0 AND NEW.finished_at > 0)
BEGIN
 INSERT INTO project_visit_counts(project, started, finished)
 SELECT project, OLD.started_at = 0 AND NEW.started_at > 0,
                 OLD.finished_at = 0 AND NEW.finished_at > 0
 FROM runs WHERE id = NEW.run_id
 ON CONFLICT(project) DO UPDATE SET started = started + excluded.started,
                                  finished = finished + excluded.finished;
END;
`

// Seed only what survives from before instrumentation. Prior resumed attempts
// cannot be reconstructed from the current lifecycle row.
func seedRunMetrics(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec(`INSERT OR IGNORE INTO kv(key,value) VALUES ('metrics/run-seeded','1')`)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return tx.Commit()
	}
	for _, q := range []string{
		`INSERT OR IGNORE INTO run_finishes SELECT id,resumes,project,status,CASE status WHEN 'failed' THEN 'other' ELSE 'none' END FROM runs WHERE status IN ('failed','canceled','succeeded')`,
		`INSERT INTO project_run_tokens SELECT r.project,SUM(r.tokens),SUM(COALESCE(v.uncached,0)) FROM runs r LEFT JOIN
   (SELECT run_id,SUM(MAX(tokens_in-tokens_cached,0)+tokens_out) AS uncached FROM visits GROUP BY run_id) v ON v.run_id=r.id GROUP BY r.project`,
	} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type RunMetric struct {
	Project, Outcome, Cause string
	Count                   int64
}

type RunMetrics struct {
	Finishes, Statuses []RunMetric
	Tokens             map[string][2]int64 // gross, uncached
	Visits             map[string][2]int64 // started, finished
}

// ReadSnapshot runs read-only queries on one SQLite transaction. The reader
// is valid only during fn; use it instead of Store to avoid reacquiring the
// single connection.
func (s *Store) ReadSnapshot(ctx context.Context, fn func(*Reader) error) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := fn(&Reader{q: tx}); err != nil {
		return err
	}
	return tx.Commit()
}

// RunMetrics reads unpaginated lifecycle and spend aggregates from one snapshot.
func (s *Store) RunMetrics(ctx context.Context) (RunMetrics, error) {
	var out RunMetrics
	err := s.ReadSnapshot(ctx, func(reader *Reader) error {
		var err error
		out, err = reader.RunMetrics(ctx)
		return err
	})
	return out, err
}

func (r *Reader) RunMetrics(ctx context.Context) (RunMetrics, error) {
	var out RunMetrics
	for _, q := range []struct {
		sql string
		dst *[]RunMetric
	}{
		{`SELECT project,outcome,cause,COUNT(*) FROM run_finishes GROUP BY project,outcome,cause ORDER BY project,outcome,cause`, &out.Finishes},
		{`SELECT project,status,'',COUNT(*) FROM runs GROUP BY project,status ORDER BY project,status`, &out.Statuses},
	} {
		rows, err := r.q.QueryContext(ctx, q.sql)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var r RunMetric
			if err := rows.Scan(&r.Project, &r.Outcome, &r.Cause, &r.Count); err != nil {
				rows.Close()
				return out, err
			}
			*q.dst = append(*q.dst, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return out, err
		}
	}
	var err error
	out.Tokens, err = r.projectMetricPairs(ctx, `SELECT project,gross,uncached FROM project_run_tokens`)
	if err != nil {
		return out, err
	}
	out.Visits, err = r.projectMetricPairs(ctx, `SELECT project,started,finished FROM project_visit_counts`)
	return out, err
}

func (r *Reader) projectMetricPairs(ctx context.Context, query string) (map[string][2]int64, error) {
	rows, err := r.q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][2]int64{}
	for rows.Next() {
		var p string
		var v [2]int64
		if err := rows.Scan(&p, &v[0], &v[1]); err != nil {
			return out, err
		}
		out[p] = v
	}
	return out, rows.Err()
}
