package resolve

import (
	"strings"
	"testing"
)

// `then: retry` and `then: wait` name the action that just ran out; the shim
// and the runner both end up failing the step, so say so up front.
func TestValidateOnLimitThenMustNotRepeat(t *testing.T) {
	for _, then := range []string{"retry", "wait"} {
		_, issues := validateYAML(t, `  start: a
  nodes:
    a:
      type: agent
      model: gpt-6.1-sol
      prompt: x
      llm: { on_limit: { rate_limited: { action: retry, max: 1, then: `+then+` } } }
      outcomes: [done]
      next: { done: $success }
`)
		all := strings.Join(issues, "\n")
		if !strings.Contains(all, "node a.llm.on_limit.rate_limited.then: "+then+" would repeat") {
			t.Errorf("then: %s not rejected:\n%s", then, all)
		}
	}
	_, issues := validateYAML(t, `  start: a
  nodes:
    a:
      type: agent
      model: gpt-6.1-sol
      prompt: x
      llm: { on_limit: { rate_limited: { action: retry, max: 1, then: fail } } }
      outcomes: [done]
      next: { done: $success }
`)
	if all := strings.Join(issues, "\n"); strings.Contains(all, "then") {
		t.Errorf("then: fail is fine:\n%s", all)
	}
}
