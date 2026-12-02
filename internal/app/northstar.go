package app

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/mauza/ai-flow/internal/northstar"
)

// NorthStar is the project's product anchor, extracted from product/README.md
// in its scratch checkout (the one the product page and map honing use), for
// the planner, every agent and llm step, and the improvement prompts. It is
// "" when the project has no product docs.
//
// It never waits on workspace I/O: it serves the last extracted value, or on a
// cold cache whatever is already checked out, and refreshes the checkout in
// the background (one refresh per project, at most every cache TTL). A project
// whose checkout does not exist yet gets no section until that refresh ends.
func (a *App) NorthStar(ctx context.Context, project string) string {
	if a.Workspaces == nil || project == "" {
		return ""
	}
	readFile := a.northStarReadFile
	if readFile == nil {
		readFile = os.ReadFile
	}
	local := func() string {
		data, err := readFile(filepath.Join(a.Workspaces.WorkDir(project), "product", "README.md"))
		if err != nil {
			return ""
		}
		return northstar.Extract(string(data))
	}
	refresh := func() string {
		if a.GitHub != nil {
			if src, err := a.ProductSource(project); err == nil {
				pctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				_, err := a.Workspaces.Ensure(pctx, project, src)
				if err == nil {
					_, err = a.Workspaces.Pull(pctx, project, src)
				}
				cancel()
				if err != nil {
					slog.Warn("north star: using the last pulled product docs", "project", project, "err", err)
				}
			}
		}
		return local()
	}
	return a.northStar.Get(project, local, refresh)
}
