package server

import (
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/engine"
)

func TestFleetEvidenceEndpoint(t *testing.T) {
	s := testServer(t, "")
	s.app.Engine = engine.New(s.app.Cfg, s.app.Store, nil, s.app.Hub, nil)
	rec := do(s.Handler(), "GET", "/api/fleet/evidence?window=36h", nil)
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "text/markdown") || !strings.HasPrefix(rec.Body.String(), "## Fleet evidence (36h)") {
		t.Fatalf("%d %s %.80s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	if rec := do(s.Handler(), "GET", "/api/fleet/evidence?window=5m", nil); rec.Code != 400 {
		t.Fatalf("a window under 1h gave %d", rec.Code)
	}
}
