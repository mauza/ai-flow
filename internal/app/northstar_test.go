package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mauza/ai-flow/internal/store"
	"github.com/mauza/ai-flow/internal/workspace"
)

func TestNorthStarReadsProductReadme(t *testing.T) {
	ws := workspace.New(t.TempDir(), nil, store.Now)
	dir := filepath.Join(ws.WorkDir("p"), "product")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# P\n\nintro\n\n## Mission\n\nServe cats.\n\n## Install\n\nrun\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		a := &App{Workspaces: ws}
		ctx := t.Context()
		_ = a.NorthStar(ctx, "none")
		_ = a.NorthStar(ctx, "p")
		synctest.Wait()
		if got := a.NorthStar(ctx, "none"); got != "" {
			t.Fatalf("no product docs should give nothing, got %q", got)
		}
		if got := a.NorthStar(ctx, "p"); !strings.Contains(got, "Serve cats.") || strings.Contains(got, "run") {
			t.Errorf("north star = %q", got)
		}
		if (&App{}).NorthStar(ctx, "p") != "" {
			t.Error("no workspaces, no north star")
		}
	})
}

func TestNorthStarColdLookupDoesNotBlock(t *testing.T) {
	ws := workspace.New(t.TempDir(), nil, store.Now)
	// Use a real deadline: a caller blocked on the cache mutex would stop
	// synctest's clock from advancing.
	guard, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	deadline := guard.Done()

	synctest.Test(t, func(t *testing.T) {
		const valueA = "## Mission\n\nServe project A."
		const valueB = "## Mission\n\nServe project B."
		pathA := filepath.Join(ws.WorkDir("a"), "product", "README.md")
		pathB := filepath.Join(ws.WorkDir("b"), "product", "README.md")
		readingA := make(chan struct{})
		releaseA := make(chan struct{})
		signalRead := sync.OnceFunc(func() { close(readingA) })
		release := sync.OnceFunc(func() { close(releaseA) })
		defer release() // synctest joins the lookups and refresh workers even on failure.

		a := &App{Workspaces: ws, northStarReadFile: func(path string) ([]byte, error) {
			switch path {
			case pathA:
				signalRead()
				<-releaseA
				return []byte(valueA), nil
			case pathB:
				return []byte(valueB), nil
			default:
				return nil, os.ErrNotExist
			}
		}}
		ctx := t.Context()
		_ = a.NorthStar(ctx, "b")
		synctest.Wait() // Seed B and let its refresh publish before starting A.
		if got := a.NorthStar(ctx, "b"); got != valueB {
			t.Fatalf("project B's seeded value = %q, want %q", got, valueB)
		}

		lookup := func(project string) <-chan string {
			result := make(chan string, 1)
			go func() { result <- a.NorthStar(ctx, project) }()
			return result
		}
		coldA := lookup("a")
		select {
		case <-readingA:
		case <-deadline:
			t.Fatal("project A's reader did not start")
		}
		cachedB := lookup("b")

		for coldA != nil || cachedB != nil {
			select {
			case got := <-coldA:
				if got != "" {
					t.Errorf("project A's cold lookup = %q, want none while its read is blocked", got)
				}
				coldA = nil
			case got := <-cachedB:
				if got != valueB {
					t.Errorf("project B's cached lookup = %q, want %q", got, valueB)
				}
				cachedB = nil
			case <-deadline:
				if coldA != nil {
					t.Error("project A's cold lookup blocked on its workspace read")
				}
				if cachedB != nil {
					t.Error("project B's cached lookup blocked while project A was reading")
				}
				coldA, cachedB = nil, nil
			}
		}

		release()
		synctest.Wait() // Wait for A's worker to publish, not just for the read to return.
		if got := a.NorthStar(ctx, "a"); got != valueA {
			t.Errorf("project A's lookup after refresh = %q, want %q", got, valueA)
		}
	})
}
