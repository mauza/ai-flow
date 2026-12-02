package northstar

import (
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const readme = `# Acme

Intro paragraph.

## Mission

Make widgets joyful.

### Detail

Sub detail stays.

## Roadmap

Q1 stuff.

## Core Principles

- Never lose data.

` + "```\n# Not a heading\n```" + `

## Install

run it
`

func TestExtractSections(t *testing.T) {
	got := Extract(readme)
	for _, want := range []string{"## Mission", "Make widgets joyful.", "Sub detail stays.", "## Core Principles", "Never lose data.", "# Not a heading"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	for _, no := range []string{"Intro paragraph", "Q1 stuff", "run it"} {
		if strings.Contains(got, no) {
			t.Errorf("unexpected %q in:\n%s", no, got)
		}
	}
}

func TestExtractFallsBackToHead(t *testing.T) {
	got := Extract("# Acme\n\nJust a readme.\n\n## Install\n\nrun\n")
	if !strings.Contains(got, "Just a readme.") || !strings.Contains(got, "run") {
		t.Errorf("want whole short file, got %q", got)
	}
	if Extract("  \n") != "" {
		t.Error("blank file should give nothing")
	}
}

func TestExtractTruncates(t *testing.T) {
	got := Extract("## Mission\n\n" + strings.Repeat("é", Budget))
	if !strings.HasSuffix(got, "(truncated)") || len(got) > Budget+len(truncated) {
		t.Errorf("bad truncation: len %d, tail %q", len(got), got[len(got)-30:])
	}
	if strings.ToValidUTF8(got, "") != got {
		t.Error("cut inside a rune")
	}
	if head := Extract(strings.Repeat("x", Budget*2)); !strings.HasSuffix(head, "(truncated)") {
		t.Error("head fallback not truncated")
	}
}

// A slow refresh must not delay callers, and concurrent misses start one.
func TestCacheNeverBlocksAndRefreshesOnce(t *testing.T) {
	var c Cache
	allowRead := make(chan struct{})
	finishRead := sync.OnceFunc(func() { close(allowRead) })
	defer finishRead()
	started := make(chan struct{}, 20)
	release := make(chan struct{})
	finishRefresh := sync.OnceFunc(func() { close(release) })
	defer finishRefresh()
	refresh := func() string {
		started <- struct{}{}
		<-release
		return "fresh"
	}
	local := func() string {
		<-allowRead
		return "disk"
	}

	done := make(chan string, 20)
	for i := 0; i < 20; i++ {
		go func() { done <- c.Get("p", local, refresh) }()
	}
	for i := 0; i < 20; i++ {
		select {
		case got := <-done:
			if got != "" {
				t.Errorf("cold get = %q, want none while the read is blocked", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a caller waited on the blocked read")
		}
	}
	finishRead()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("refresh did not start")
	}
	select {
	case <-started:
		t.Fatal("a second refresh started while one was running")
	case <-time.After(50 * time.Millisecond):
	}
	if got := c.Get("p", local, refresh); got != "disk" {
		t.Errorf("while refreshing = %q, want the last value", got)
	}

	finishRefresh()
	deadline := time.Now().Add(2 * time.Second)
	for c.Get("p", local, refresh) != "fresh" {
		if time.Now().After(deadline) {
			t.Fatal("refreshed value never served")
		}
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case <-started:
		t.Fatal("refreshed again inside the TTL")
	case <-time.After(50 * time.Millisecond):
	}
}

func TestCacheRefreshesStaleValue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := Cache{TTL: time.Millisecond}
		local := func() string { return "disk" }
		_ = c.Get("p", local, func() string { return "old" })
		synctest.Wait()

		time.Sleep(c.TTL)
		refresh := func() string { return "new" }
		if got := c.Get("p", local, refresh); got != "old" {
			t.Fatalf("stale = %q, want old", got)
		}
		synctest.Wait()
		if got := c.Get("p", local, refresh); got != "new" {
			t.Fatalf("after refresh = %q, want new", got)
		}
	})
}

func TestSection(t *testing.T) {
	if Section("") != "" {
		t.Error("no text, no section")
	}
	if s := Section("x"); !strings.HasPrefix(s, "## Product north star\n") || !strings.Contains(s, "\n\nx\n\n") {
		t.Errorf("section: %q", s)
	}
}
