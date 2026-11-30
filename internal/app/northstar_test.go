package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/workspace"
)

func TestNorthStarReadsProductReadme(t *testing.T) {
	ws := workspace.New(t.TempDir(), nil, store.Now)
	a := &App{Workspaces: ws}
	ctx := context.Background()
	if got := a.NorthStar(ctx, "p"); got != "" {
		t.Fatalf("no product docs should give nothing, got %q", got)
	}

	// The miss above is cached: a new file shows up only after the TTL.
	dir := filepath.Join(ws.WorkDir("p"), "product")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# P\n\nintro\n\n## Mission\n\nServe cats.\n\n## Install\n\nrun\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := a.NorthStar(ctx, "p"); got != "" {
		t.Fatalf("expected the cached miss, got %q", got)
	}
	a2 := &App{Workspaces: ws}
	got := a2.NorthStar(ctx, "p")
	if !strings.Contains(got, "Serve cats.") || strings.Contains(got, "run") {
		t.Errorf("north star = %q", got)
	}
	if (&App{}).NorthStar(ctx, "p") != "" {
		t.Error("no workspaces, no north star")
	}
}
