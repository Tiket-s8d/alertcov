package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPolicyValidation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.yaml")
	base := `id: test
name: Test
severity: warning
scope: {resource: pod}
checks: [alert_exists, {type: alert_scope}, alert_health]
`
	for _, tc := range []struct {
		name, body string
		valid      bool
	}{
		{"legacy", "semantic: {metric: x, condition: {operator: '>', value: 0}}", true},
		{"empty", "detect: {any_of: []}", false},
		{"behavior only", "detect: {any_of: [{metric: x, behavior: {kind: gauge, healthy: 42, failure: 43, within: 5m, recovery: 15m}}]}", true},
		{"invalid behavior", "detect: {any_of: [{metric: x, behavior: {kind: counter, healthy: 2, failure: 0, recovery: 15m}}]}", false},
		{"bad deadline", "detect: {any_of: [{metric: x, behavior: {kind: binary, failure: 1, within: bad, recovery: 15m}}]}", false},
		{"mixed", "semantic: {metric: x}\ndetect: {any_of: [{metric: x}]}", false},
		{"bad key", "detect: {any_of: [{metric: x, conditions: {operator: '>', value: 0}}]}", false},
		{"missing value", "detect: {any_of: [{metric: x, condition: {operator: '>'}}]}", false},
		{"bad operator", "detect: {any_of: [{metric: x, functions: {any_of: [raw]}, condition: {operator: '=', value: 1}}]}", false},
		{"invalid healthy state", "detect: {any_of: [{metric: x, labels: {state: err}, healthy_labels: {state: err}, condition: {operator: '>', value: 0}}]}", false},
		{"join", "detect: {any_of: [{metric: x, requires: {metric: y, on: [pod, pod], max_age: 5m}, condition: {operator: '>', value: 0}}]}", false},
		{"missing window", "detect: {any_of: [{metric: x, functions: {any_of: [rate]}, condition: {detect_positive_delta: true}}]}", false},
		{"reversed window", "detect: {any_of: [{metric: x, functions: {any_of: [rate]}, window: {min: 5m, max: 4m}, condition: {detect_positive_delta: true}}]}", false},
		{"multiple args", "detect: {any_of: [{metric: x, functions: {any_of: [quantile_over_time]}, window: {min: 1m, max: 4m}, condition: {operator: '>', value: 0}}]}", false},
		{"conflicting comparisons", "detect: {any_of: [{metric: x, functions: {any_of: [increase]}, window: {min: 1m, max: 4m}, condition: {operator: '>', value: 0, detect_positive_delta: true}}]}", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(base+tc.body+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := LoadRule(path); (err == nil) != tc.valid {
				t.Fatalf("valid=%v, err=%v", tc.valid, err)
			}
		})
	}
}

func TestDeclarativePolicyValidation(t *testing.T) {
	const base = `id: test
name: Test
severity: warning
scope: {resource: pod}
checks: [alert_exists, alert_scope, alert_health]
detect:
  any_of:
    - metric: score
      dependencies:
        - on: [namespace, pod]
          any_of:
            - metric: samples
              function: increase
              window: 2m
              labels: {kind: completed}
              condition: {operator: ">", value: 0}
      behavior:
        phases:
          - {name: wait, after: 1m, expect: inactive}
          - {name: run, after: for, expect: firing}
        series:
          - {metric: $source, values: [0, 1]}
          - {metric: samples, labels: {kind: completed}, values: [0, 5]}
`
	path := filepath.Join(t.TempDir(), "test.yaml")
	check := func(doc string) error {
		t.Helper()
		if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadRule(path)
		return err
	}
	if err := check(base); err != nil {
		t.Fatal(err)
	}
	for _, edit := range [][2]string{
		{"[namespace, pod]", "[pod, pod]"},
		{"window: 2m", "window: 0s"},
		{", value: 0", ""},
		{"name: run", "name: wait"},
		{"after: for", "after: -1s"},
		{"expect: inactive", "expect: firing"},
		{"[0, 1]", "[hold, 1]"},
		{"[0, 1]", "[0]"},
		{"[0, 1]", "[0, now-bad]"},
		{"[0, 1]", "[0, 1], peer_values: [0]"},
		{"[0, 1]", "[0, 1], labels: {pod: fake}"},
		{"{metric: samples, labels: {kind: completed}", "{metric: score"},
		{"{metric: samples,", "{metric: missing,"},
		{"{kind: completed}, values", "{kind: different}, values"},
		{"phases:", "kind: gauge\n        phases:"},
	} {
		if err := check(strings.Replace(base, edit[0], edit[1], 1)); err == nil {
			t.Errorf("accepted invalid edit %q -> %q", edit[0], edit[1])
		}
	}
}

func TestLegacyBehaviorMigration(t *testing.T) {
	const doc = `id: old
name: Legacy
severity: warning
scope: {resource: pod}
checks: [alert_exists, alert_scope, alert_health]
detect:
  any_of:
    - metric: status
      labels: {state: failed}
      healthy_labels: {state: ok}
      condition: {operator: ">", value: 0}
      requires: {metric: last_event, alternative_counter: events, max_age: 5m, on: [pod]}
      behavior: {kind: binary, healthy: 1, failure: 1, recovery: 10m}
`
	path := filepath.Join(t.TempDir(), "old.yaml")
	if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	rule, err := LoadRule(path)
	if err != nil {
		t.Fatal(err)
	}
	s := rule.Semantic
	if s.Requires != nil || len(s.Dependencies) != 1 || len(s.Dependencies[0].AnyOf) != 3 || s.Dependencies[0].AnyOf[0].Condition.Value != 300 {
		t.Fatalf("invalid migration: %+v", s)
	}
	if b := s.Behavior; len(b.Phases) != 5 || len(b.Series) != 4 || b.Series[1].Values[0] != "0" || b.Series[2].Values[0] != "start-5m1s" {
		t.Fatalf("invalid legacy timeline: %+v", b)
	}
}
