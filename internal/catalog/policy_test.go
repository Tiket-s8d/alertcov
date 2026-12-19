package catalog

import (
	"os"
	"path/filepath"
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
