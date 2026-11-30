package config

import (
	"strings"
	"testing"
)

func TestParseHealthQueries(t *testing.T) {
	long := strings.Repeat("a", 100)
	cases := []struct {
		name, in string
		want     []HealthQuery
		err      string
	}{
		{"objects", `[{"name":"5xx","query":"rate(x[5m])","max":0.05}]`, []HealthQuery{{Name: "5xx", Query: "rate(x[5m])", Max: 0.05}}, ""},
		{"bare strings get a derived name", `["sum(rate(x[5m]))", "up"]`, []HealthQuery{{Name: "sum(rate(x[5m]))", Query: "sum(rate(x[5m]))"}, {Name: "up", Query: "up"}}, ""},
		{"mixed", `["up", {"query":"down"}]`, []HealthQuery{{Name: "up", Query: "up"}, {Name: "down", Query: "down"}}, ""},
		{"single object", `{"name":"n","query":"q"}`, []HealthQuery{{Name: "n", Query: "q"}}, ""},
		{"long query name is clipped", `["` + long + `"]`, []HealthQuery{{Name: long[:59] + "…", Query: long}}, ""},
		{"empty query", `[{"name":"n"}]`, nil, "queries[0]: query is empty"},
		{"blank string", `["  "]`, nil, "queries[0]: query is empty"},
		{"number", `[1]`, nil, "queries[0]: want a PromQL string or {name, query, max}"},
		{"not json", `sum(rate(x[5m]))`, nil, "want a JSON list"},
		{"empty list is valid: the action reports unavailable", `[]`, []HealthQuery{}, ""},
		{"empty list with space", ` [ ] `, []HealthQuery{}, ""},
	}
	for _, c := range cases {
		got, err := ParseHealthQueries(c.in)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s: err = %v, want %q", c.name, err, c.err)
			}
			continue
		}
		if err != nil || len(got) != len(c.want) {
			t.Errorf("%s: got %+v, %v", c.name, got, err)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("%s[%d]: got %+v, want %+v", c.name, i, got[i], c.want[i])
			}
		}
	}
}
