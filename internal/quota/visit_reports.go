package quota

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/mauza/ai-flow/internal/store"
)

const (
	unconfirmedFor   = time.Hour
	pendingKeyPrefix = "quota/pending/"
	receiptKeyPrefix = "quota/receipt/"
)

type quotaEvidence struct {
	Until time.Time // hard expiry of unconfirmed evidence
	Reset time.Time // bounded reset, usable only with corroboration
}

func quotaTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

// RecordVisitQuotaReport accepts one report per stored visit, regardless of
// how many grants that visit receives. Both reports must still be live at
// promotion; neither can contribute a reset later than it originally claimed.
func (t *Tracker) RecordVisitQuotaReport(upstream string, visit *store.Visit, receivedAt time.Time, resetIn time.Duration) {
	key := fmt.Sprintf("%s%s/%d", receiptKeyPrefix, visit.RunID, visit.Seq)
	var deadline time.Time
	if visit.Deadline > 0 {
		deadline = time.UnixMilli(visit.Deadline)
	}
	reset := receivedAt.Add(quotaReset(resetIn))
	next := quotaEvidence{Until: minTime(reset, receivedAt.Add(unconfirmedFor)), Reset: reset}

	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if _, seen := t.seen[key]; seen || (!deadline.IsZero() && !deadline.After(now)) {
		return
	}

	set := map[string]string{key: quotaTime(deadline)}
	var del []string
	pendingKey := pendingKeyPrefix + upstream
	var confirmed time.Time
	if next.Until.After(now) && !t.exhausted[upstream].After(now) {
		if prev := t.pending[upstream]; prev.Until.After(now) {
			confirmed = minTime(prev.Reset, next.Reset)
			set[exhaustedKeyPrefix+upstream] = quotaTime(confirmed)
			del = append(del, pendingKey, legacyExhaustedKeyPrefix+upstream)
		} else {
			encoded, _ := json.Marshal(next) // both times are derived from the server clock
			set[pendingKey] = string(encoded)
		}
	}
	// Commit the receipt and the hold transition together before publishing it.
	if t.kv != nil {
		if err := t.kv.WriteKV(context.Background(), set, del); err != nil {
			slog.Warn("persist visit quota report", "upstream", upstream, "err", err)
			return
		}
	}
	t.seen[key] = deadline
	if !confirmed.IsZero() {
		t.exhausted[upstream] = confirmed
		delete(t.pending, upstream)
	} else if _, pending := set[pendingKey]; pending {
		t.pending[upstream] = next
	}
}

// holdUntil requires the tracker lock.
func (t *Tracker) holdUntil(upstream string) time.Time {
	pending, confirmed := t.pending[upstream].Until, t.exhausted[upstream]
	if pending.After(confirmed) {
		return pending
	}
	return confirmed
}

func (t *Tracker) loadVisitQuotaState(rows map[string]string) error {
	now := t.now()
	for key, value := range rows {
		if strings.HasPrefix(key, receiptKeyPrefix) {
			deadline, err := time.Parse(time.RFC3339Nano, value)
			if err != nil {
				return fmt.Errorf("invalid quota receipt %q: %w", key, err)
			}
			t.seen[key] = deadline
		} else if upstream, ok := strings.CutPrefix(key, pendingKeyPrefix); ok {
			var evidence quotaEvidence
			if err := json.Unmarshal([]byte(value), &evidence); err != nil {
				return fmt.Errorf("invalid quota evidence for %q: %w", upstream, err)
			}
			if evidence.Until.After(now) {
				t.pending[upstream] = evidence
			}
		}
	}
	return nil
}

// An expired visit deadline is also the end of its authorization to report.
func (t *Tracker) pruneVisitReceipts(ctx context.Context) {
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	var expired []string
	for key, deadline := range t.seen {
		if !deadline.IsZero() && !deadline.After(now) {
			expired = append(expired, key)
		}
	}
	if t.kv != nil && len(expired) > 0 {
		if err := t.kv.WriteKV(ctx, nil, expired); err != nil {
			slog.Warn("prune quota receipts", "err", err)
			return
		}
	}
	for _, key := range expired {
		delete(t.seen, key)
	}
}
