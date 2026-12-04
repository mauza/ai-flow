package engine

import (
	"strings"
	"testing"
)

func TestFailureExcerpt(t *testing.T) {
	var log strings.Builder
	for i := 0; i < 300; i++ {
		log.WriteString("2026-10-31T21:27:20.0755383Z ok 1 - fine\n")
	}
	log.WriteString("2026-10-31T21:27:22.8603622Z \x1b[31mnot ok 285 - saved result reopens\n2026-10-31T21:27:22.8619696Z   error: \"Cannot read properties of undefined\"\n")
	for i := 0; i < 300; i++ {
		log.WriteString("2026-10-31T21:27:23.0000000Z ok 2 - fine\n")
	}
	got := failureExcerpt(log.String(), 3000)
	if !strings.Contains(got, "not ok 285") || !strings.Contains(got, "Cannot read") || strings.Contains(got, "2026-10-31T") || strings.Contains(got, "\x1b") || strings.Count(got, "ok 1 - fine") > 2 {
		t.Fatalf("excerpt:\n%s", got)
	}
	if tail := failureExcerpt("a\nb\nc", 3000); tail != "a\nb\nc" {
		t.Fatalf("no failure lines: want the tail, got %q", tail)
	}
}

func TestFailureExcerptGitHubErrorIncludesPrecedingContext(t *testing.T) {
	var log strings.Builder
	for i := 0; i < 60; i++ {
		log.WriteString("2026-12-01T07:21:00.0000000Z #10 downloading layer\n")
	}
	log.WriteString("2026-12-01T07:23:19.6166477Z #27 99.46 npm error sharp: Installation error: Status 618 jwt:expired\n")
	log.WriteString("2026-12-01T07:23:20.1153712Z #27 ERROR: process \"/bin/sh -c npm ci\" did not complete successfully: exit code: 1\n")
	for i := 0; i < 10; i++ {
		log.WriteString("2026-12-01T07:23:20.5000000Z #27 ------\n")
	}
	log.WriteString("2026-12-01T07:23:21.0000000Z ##[error]Process completed with exit code 2.\n")
	got := failureExcerpt(log.String(), 3000)
	if !strings.Contains(got, "Status 618 jwt:expired") || !strings.Contains(got, "##[error]Process completed with exit code 2.") {
		t.Fatalf("expected preceding build error before ##[error], got:\n%s", got)
	}
}
