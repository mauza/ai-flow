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
// "" when the project has no product docs. The checkout is refreshed at most
// once per cache TTL; a failed refresh falls back to the last pulled files.
func (a *App) NorthStar(ctx context.Context, project string) string {
	if a.Workspaces == nil || project == "" {
		return ""
	}
	return a.northStar.Get(project, func() string {
		if a.GitHub != nil {
			if src, err := a.ProductSource(project); err == nil {
				pctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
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
		data, err := os.ReadFile(filepath.Join(a.Workspaces.WorkDir(project), "product", "README.md"))
		if err != nil {
			return ""
		}
		return northstar.Extract(string(data))
	})
}
