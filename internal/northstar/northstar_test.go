package northstar

import (
	"strings"
	"testing"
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

func TestCacheLoadsOncePerTTL(t *testing.T) {
	var c Cache
	n := 0
	load := func() string { n++; return "" }
	c.Get("p", load)
	c.Get("p", load)
	c.Get("q", load)
	if n != 2 {
		t.Errorf("loads = %d, want 2 (an empty result is cached too)", n)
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
