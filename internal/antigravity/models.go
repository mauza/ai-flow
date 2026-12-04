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
			if !avail[slug] {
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

// Unavailable reports whether slug is absent from the cached `agy models` set
// for upstream. Returns false when upstream has no cached set yet (fail-open).
func (c *ModelCache) Unavailable(upstream, slug string) (string, bool) {
	c.mu.RLock()
	avail := c.models[upstream]
	c.mu.RUnlock()
	if len(avail) == 0 || avail[slug] {
		return "", false
	}
	return fmt.Sprintf("model %q is not offered by `agy models` on upstream %q", slug, upstream), true
}
