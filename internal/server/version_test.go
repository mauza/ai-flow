package server

import (
	"encoding/json"
	"strings"
	"testing"
)

// A project that is ai-flow itself points deploy.versions at this endpoint;
// it must be open (no token) and JSON, not the SPA shell.
func TestVersionEndpointIsOpenJSON(t *testing.T) {
	s := testServer(t, "secret")
	sha := strings.Repeat("ab", 20)
	s.Build = BuildInfo{Version: "v1-3-gabababa", Commit: sha, BuildTime: "2026-11-29T12:00:00Z"}
	rec := do(s.Handler(), "GET", "/api/version", nil)
	if rec.Code != 200 || !strings.HasPrefix(rec.Header().Get("Content-Type"), "application/json") {
		t.Fatalf("%d %s %s", rec.Code, rec.Header().Get("Content-Type"), rec.Body)
	}
	var got map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["version"] != "v1-3-gabababa" || got["commit"] != sha || got["build_time"] != "2026-11-29T12:00:00Z" {
		t.Fatalf("%v", got)
	}
}

func TestVersionEndpointDefaultsToEmpty(t *testing.T) {
	rec := do(newTestServer(t, ""), "GET", "/api/version", nil)
	if strings.TrimSpace(rec.Body.String()) != `{"version":"","commit":"","build_time":""}` {
		t.Fatal(rec.Body.String())
	}
}
