// Package northstar extracts the product anchor (mission, vision, north-star
// goal, principles) from a project's human-owned product/README.md, so every
// step that decides what to do can be shown it.
package northstar

import (
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// Budget caps what a prompt gets, in bytes.
const Budget = 4096

const truncated = "\n… (truncated)"

var keywords = []string{"mission", "vision", "goal", "north star", "north-star", "principle"}

// Extract returns the sections of a product README whose headings mention the
// mission, vision, goal, north star or principles (with their subsections), or
// the head of the file when none does. Empty when the file is blank.
func Extract(md string) string {
	md = strings.TrimSpace(md)
	if md == "" {
		return ""
	}
	var out []string
	inFence := false
	keep := 0 // level of the matched heading whose section we are inside; 0 = none
	for _, l := range strings.Split(md, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "```") {
			inFence = !inFence
		} else if lvl, title := heading(l); lvl > 0 && !inFence {
			if keep > 0 && lvl <= keep {
				keep = 0
			}
			if keep == 0 && matches(title) {
				keep = lvl
			}
		}
		if keep > 0 {
			out = append(out, l)
		}
	}
	s := md
	if len(out) > 0 {
		s = strings.TrimSpace(strings.Join(out, "\n"))
	}
	if len(s) > Budget {
		cut := Budget
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = strings.TrimRight(s[:cut], " \t\r\n") + truncated
	}
	return s
}

func heading(l string) (int, string) {
	t := strings.TrimSpace(l)
	n := len(t) - len(strings.TrimLeft(t, "#"))
	if n == 0 || n > 6 || len(t) == n || t[n] != ' ' {
		return 0, ""
	}
	return n, strings.TrimSpace(t[n:])
}

func matches(title string) bool {
	title = strings.ToLower(title)
	for _, k := range keywords {
		if strings.Contains(title, k) {
			return true
		}
	}
	return false
}

// Cache remembers each project's extracted north star for TTL, including "none",
// so steps do not read or fetch the product docs every time. The zero value
// uses a ten minute TTL.
type Cache struct {
	TTL time.Duration

	mu sync.Mutex
	m  map[string]entry
}

type entry struct {
	text string
	at   time.Time
}

// Get returns the cached text for project, calling load when it is missing or
// stale.
func (c *Cache) Get(project string, load func() string) string {
	ttl := c.TTL
	if ttl == 0 {
		ttl = 10 * time.Minute
	}
	c.mu.Lock()
	e, ok := c.m[project]
	c.mu.Unlock()
	if ok && time.Since(e.at) < ttl {
		return e.text
	}
	text := load()
	c.mu.Lock()
	if c.m == nil {
		c.m = map[string]entry{}
	}
	c.m[project] = entry{text, time.Now()}
	c.mu.Unlock()
	return text
}

// Section wraps text as the prompt section every consumer shares; "" for none.
func Section(text string) string {
	if text == "" {
		return ""
	}
	return "## Product north star\n\nThe product owner's anchor for this project (from `product/README.md`). " +
		"Choose work, trade-offs and wording that serve it, and do not violate its principles.\n\n" + text + "\n\n"
}
