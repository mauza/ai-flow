package northstar

import (
	"strings"
	"testing"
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
	started := make(chan struct{}, 8)
	release := make(chan struct{})
	refresh := func() string {
		started <- struct{}{}
		<-release
		return "fresh"
	}
	local := func() string { return "disk" }

	done := make(chan string, 20)
	for i := 0; i < 20; i++ {
		go func() { done <- c.Get("p", local, refresh) }()
	}
	for i := 0; i < 20; i++ {
		select {
		case got := <-done:
			if got != "disk" {
				t.Errorf("cold get = %q, want the local read", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("a caller waited on the blocked refresh")
		}
	}
	<-started
	select {
	case <-started:
		t.Fatal("a second refresh started while one was running")
	case <-time.After(50 * time.Millisecond):
	}
	if got := c.Get("p", local, refresh); got != "disk" {
		t.Errorf("while refreshing = %q, want the last value", got)
	}

	close(release)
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
	c := Cache{TTL: time.Millisecond}
	local := func() string { return "old" }
	n := 0
	refresh := func() string { n++; return "new" }
	if got := c.Get("p", local, refresh); got != "old" {
		t.Fatalf("cold = %q", got)
	}
	deadline := time.Now().Add(2 * time.Second)
	for c.Get("p", local, refresh) != "new" {
		if time.Now().After(deadline) {
			t.Fatal("stale value never refreshed")
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func TestSection(t *testing.T) {
	if Section("") != "" {
		t.Error("no text, no section")
	}
	if s := Section("x"); !strings.HasPrefix(s, "## Product north star\n") || !strings.Contains(s, "\n\nx\n\n") {
		t.Errorf("section: %q", s)
	}
}
