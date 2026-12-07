package antigravity

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	ansiRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*$`)
)

// ParseModels extracts model slugs from `agy models` output. Each model line
// starts with a slug followed by whitespace and a human-readable display name;
// carriage-return spinner frames on the first line are stripped.
func ParseModels(output string) map[string]bool {
	out := map[string]bool{}
	for _, rawLine := range strings.Split(output, "\n") {
		if i := strings.LastIndexByte(rawLine, '\r'); i >= 0 {
			rawLine = rawLine[i+1:]
		}
		line := strings.TrimSpace(ansiRe.ReplaceAllString(rawLine, ""))
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		slug := fields[0]
		if !slugRe.MatchString(slug) || !strings.Contains(slug, "-") {
			continue
		}
		out[slug] = true
	}
	return out
}

// ListModels runs `agy models` in an isolated HOME with the upstream's auth
// and returns the set of model slugs the CLI currently accepts.
func ListModels(ctx context.Context, binary, authEnv, authFile string) (map[string]bool, error) {
	bin := binary
	if bin == "" {
		bin = DefaultBinary()
	}
	tmp, err := os.MkdirTemp("", "ai-flow-agy-models-*")
	if err != nil {
		return nil, fmt.Errorf("antigravity temp dir: %w", err)
	}
	defer os.RemoveAll(tmp)

	home := filepathJoin(tmp, "home")
	if err := WriteAuth(home, authEnv, authFile); err != nil {
		return nil, err
	}

	callCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	cmd := exec.CommandContext(callCtx, bin, "models")
	cmd.Dir = tmp
	cmd.Env = cleanExecEnv(home)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return nil, fmt.Errorf("agy models: %s", truncate(msg, 300))
	}
	models := ParseModels(stdout.String())
	if len(models) == 0 {
		return nil, fmt.Errorf("agy models returned no models")
	}
	return models, nil
}

func filepathJoin(a, b string) string { return a + string(os.PathSeparator) + b }

// UpstreamProbe describes one Antigravity upstream to check with `agy models`.
type UpstreamProbe struct {
	Name     string
	Binary   string
	AuthEnv  string
	AuthFile string
}

// ModelCache caches the last successful `agy models` set per Antigravity
// upstream so retired slugs are omitted from planning before any run hits them.
// It fails open when an upstream has not yet been probed successfully.
type ModelCache struct {
	mu     sync.RWMutex
	models map[string]map[string]bool
	list   func(ctx context.Context, binary, authEnv, authFile string) (map[string]bool, error)
}

func NewModelCache() *ModelCache {
	return &ModelCache{
		models: map[string]map[string]bool{},
		list:   ListModels,
	}
}

// Refresh probes each Antigravity upstream and logs any configured models that
// `agy models` no longer lists.
func (c *ModelCache) Refresh(ctx context.Context, upstreams []UpstreamProbe, configured map[string][]string) {
	for _, up := range upstreams {
		avail, err := c.list(ctx, up.Binary, up.AuthEnv, up.AuthFile)
		if err != nil {
			slog.Warn("antigravity model preflight failed", "upstream", up.Name, "err", err)
			continue
		}
		c.mu.Lock()
		c.models[up.Name] = avail
		c.mu.Unlock()

		var missing []string
		for _, slug := range configured[up.Name] {
			if _, out := selectionUnavailable(avail, up.Name, slug, ""); out {
				missing = append(missing, slug)
			}
		}
		slices.Sort(missing)
		if len(missing) > 0 {
			slog.Warn("antigravity catalog models not offered by agy", "upstream", up.Name, "missing", missing, "available", len(avail))
		} else {
			slog.Info("antigravity model preflight ok", "upstream", up.Name, "available", len(avail))
		}
	}
}

// Unavailable checks a model selection with no explicit effort.
func (c *ModelCache) Unavailable(upstream, slug string) (string, bool) {
	return c.SelectionUnavailable(upstream, slug, "")
}

// SelectionUnavailable checks the last successful listing for this upstream.
// Agy accepts family names as well as concrete variant slugs. With --effort,
// it selects an advertised variant in that family.
func (c *ModelCache) SelectionUnavailable(upstream, slug, effort string) (string, bool) {
	c.mu.RLock()
	avail := c.models[upstream]
	c.mu.RUnlock()
	return selectionUnavailable(avail, upstream, slug, effort)
}

// Effort names from agy --help. The listing, not this vocabulary, decides
// which efforts a particular model supports.
var effortLevels = []string{"low", "medium", "high", "xhigh", "max"}

func selectionUnavailable(avail map[string]bool, upstream, slug, effort string) (string, bool) {
	// Provider URLs describe custom models outside the account listing.
	if len(avail) == 0 || strings.Contains(slug, "://") {
		return "", false
	}
	base := slug
	if avail[slug] {
		for _, level := range effortLevels {
			if family, ok := strings.CutSuffix(slug, "-"+level); ok {
				base = family
				break
			}
		}
	}
	var offered []string
	for _, level := range effortLevels {
		if avail[base+"-"+level] {
			offered = append(offered, level)
		}
	}
	if !avail[slug] && len(offered) == 0 {
		return fmt.Sprintf("model slug %q is not offered by `agy models` on upstream %q; choose a listed model", slug, upstream), true
	}
	if effort != "" && len(offered) > 0 && !slices.Contains(offered, effort) {
		return fmt.Sprintf("`agy models` on upstream %q offers effort %s for %q; set llm.thinking to an offered level or omit it", upstream, strings.Join(offered, ", "), base), true
	}
	return "", false
}

// AgentEffort is the value the direct agent harness passes to --effort.
func AgentEffort(thinking string, reasoning bool, format string) string {
	if reasoning && format == "reasoning_effort" {
		return thinking
	}
	return ""
}
