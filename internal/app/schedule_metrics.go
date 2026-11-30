package app

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/mauza/ai-flow/internal/config"
	"github.com/mauza/ai-flow/internal/store"
)

const limitHoldPrefix = "schedule-limit/"

type limitReason string

const (
	holdQuota  limitReason = "quota"
	holdActive limitReason = "active_runs"
	holdTasks  limitReason = "open_tasks"
	holdPRs    limitReason = "open_prs"
)

type limitHold struct {
	Since  int64       `json:"since"`
	Reason limitReason `json:"reason"`
}

type scheduleHolds struct {
	Trigger, Queued limitHold
}

func limitHoldKey(project, name string) string { return limitHoldPrefix + project + "/" + name }

func observeHold(old limitHold, reason limitReason) limitHold {
	if reason == "" {
		return limitHold{}
	}
	if old.Reason == reason {
		return old
	}
	return limitHold{Since: store.Now(), Reason: reason}
}

func (a *App) observeTriggerHold(ctx context.Context, project, name string, reason limitReason) error {
	key := limitHoldKey(project, name)
	raw, err := a.Store.GetKV(ctx, key)
	if err != nil && err != store.ErrNotFound {
		return err
	}
	var h scheduleHolds
	_ = json.Unmarshal([]byte(raw), &h)
	next := observeHold(h.Trigger, reason)
	if h.Trigger == next {
		return nil
	}
	h.Trigger = next
	return writeScheduleHolds(ctx, a.Store, key, h)
}

func (a *App) observeQueuedHolds(ctx context.Context, project string, holds map[string]limitReason) error {
	p := a.Cfg.Current().Projects[project]
	if p == nil {
		return nil
	}
	rows, err := a.Store.ListKV(ctx, limitHoldPrefix+project+"/")
	if err != nil {
		return err
	}
	for i := range p.Spec.Schedules {
		sc := &p.Spec.Schedules[i]
		key := limitHoldKey(project, sc.Name)
		var h scheduleHolds
		_ = json.Unmarshal([]byte(rows[key]), &h)
		before := h
		h.Queued = observeHold(h.Queued, holds[sc.Name])
		// Pacing can clear its hold during the retry delay. Saved-flow
		// triggers can also be held by their resolved models, which are
		// checked again on the next trigger attempt.
		if h.Trigger.Reason == holdQuota && strings.TrimSpace(sc.Flow) == "" {
			if _, _, dec := a.schedulePacing(ctx, project, *sc); !dec.Hold {
				h.Trigger = limitHold{}
			}
		}
		if h == before {
			continue
		}

		if err := writeScheduleHolds(ctx, a.Store, key, h); err != nil {
			return err
		}
	}
	return nil
}

func writeScheduleHolds(ctx context.Context, s *store.Store, key string, h scheduleHolds) error {
	if h == (scheduleHolds{}) {
		return s.WriteKV(ctx, nil, []string{key})
	}
	raw, _ := json.Marshal(h)
	return s.SetKV(ctx, key, string(raw))
}

func inactiveLimitHoldKeys(ctx context.Context, st *store.Store, cfg *config.Config) ([]string, error) {
	rows, err := st.ListKV(ctx, limitHoldPrefix)
	if err != nil {
		return nil, err
	}
	var del []string
	for key := range rows {
		p, n, _ := strings.Cut(strings.TrimPrefix(key, limitHoldPrefix), "/")
		live := false
		if project := cfg.Projects[p]; project != nil {
			for _, sc := range project.Spec.Schedules {
				if sc.Name == n && sc.IsEnabled() {
					live = true
					break
				}
			}
		}
		if !live {
			del = append(del, key)
		}
	}
	return del, nil
}

// scheduleLimitAges reads local records without ticking the scheduler.
func scheduleLimitAges(ctx context.Context, reader *store.Reader, cfg *config.Config, now int64) (map[string]map[string]float64, error) {
	rows, err := reader.ListKV(ctx, limitHoldPrefix)
	if err != nil {
		return nil, err
	}
	paused, err := reader.ListKV(ctx, "schedule-paused/")
	if err != nil {
		return nil, err
	}
	out := map[string]map[string]float64{}
	for p, project := range cfg.Projects {
		out[p] = map[string]float64{}
		for _, sc := range project.Spec.Schedules {
			if !sc.IsEnabled() || paused[schedulePausedKey(p, sc.Name)] != "" {
				continue
			}
			var h scheduleHolds
			if json.Unmarshal([]byte(rows[limitHoldKey(p, sc.Name)]), &h) != nil {
				continue
			}
			for _, v := range []limitHold{h.Trigger, h.Queued} {
				if v.Reason != "" {
					out[p][sc.Name] = max(out[p][sc.Name], float64(now-v.Since)/1000)
				}
			}
		}
	}
	return out, nil
}
