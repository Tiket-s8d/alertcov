package engine

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"alertcov/internal/behavior"
	"alertcov/internal/catalog"
	"alertcov/internal/domain"
)

const customPolicy = `id: throttled
name: Slow drain
severity: warning
scope: {resource: pod}
checks: [alert_exists, alert_scope, alert_health]
detect:
  any_of:
    - metric: primary_score
      functions: {any_of: [raw]}
      condition: {operator: ">", value: 100}
      dependencies:
        - on: [namespace, pod]
          any_of:
            - metric: work_backlog
              function: raw
              condition: {operator: ">", value: 8}
        - on: [namespace, pod]
          any_of:
            - metric: traffic
              function: raw
              condition: {operator: ">", value: 0}
      behavior:
        phases:
          - {name: warmup, after: 1m, expect: inactive}
          - {name: suppressed, after: 1m, expect: inactive}
          - {name: incident, after: 1m, expect: firing}
          - {name: fixed, after: 1m, expect: inactive}
        series:
          - values: [0, 120, 120, 0]
          - metric: work_backlog
            values: [0, 5, 10, 10]
          - metric: traffic
            values: [1, 1, 1, 1]
`

func TestCustomTimeline(t *testing.T) {
	path := filepath.Join(t.TempDir(), "throttled.yaml")
	load := func(doc string) domain.Rule {
		t.Helper()
		if err := os.WriteFile(path, []byte(doc), 0600); err != nil {
			t.Fatal(err)
		}
		rule, err := catalog.LoadRule(path)
		if err != nil {
			t.Fatal(err)
		}
		return rule
	}
	w := domain.Workload{Namespace: "test", Replicas: 1, Containers: []domain.Container{{Pod: "worker", Name: "app"}}}
	const partial = "(primary_score > 100) and on(namespace,pod) (work_backlog > 8)"
	const complete = partial + " and on(namespace,pod) (traffic > 0)"
	evaluate := func(rule domain.Rule, query string, runner behavior.Runner) domain.Scenario {
		a := domain.Alert{Name: "Custom", Query: query, Interval: time.Minute}
		plan := PrepareBehavior(rule, domain.Inventory{Alerts: []domain.Alert{a}})
		return (Engine{}).EvaluateBehavior(t.Context(), w, plan, runner, &Fixture{})
	}
	rule := load(customPolicy)
	if err := CheckExpression(rule, complete); err != nil {
		t.Fatal(err)
	}
	if err := CheckExpression(rule, partial); err == nil {
		t.Fatal("missing second dependency")
	}
	runner := &testBehaviorRunner{status: domain.Pass}
	if got := evaluate(rule, partial, runner); got.Status != domain.Fail || len(runner.inputs) != 0 || !strings.Contains(got.Candidates[0].Checks[0].Reason, "traffic") {
		t.Fatalf("missing dependency must fail before running the tool: %+v", got)
	}
	t.Run("vmalert-tool", func(t *testing.T) {
		path := os.Getenv("VMALERT_TOOL")
		if path == "" {
			t.Skip("set VMALERT_TOOL to run the synthetic test")
		}
		tool, err := behavior.NewTool(path)
		if err != nil {
			t.Fatal(err)
		}
		if got := evaluate(rule, complete, tool); got.Status != domain.Pass {
			t.Fatalf("expected pass: %+v", got)
		}
		changed := load(strings.Replace(customPolicy, "[0, 5, 10, 10]", "[0, 5, 8, 10]", 1))
		got := evaluate(changed, complete, tool)
		if got.Status != domain.Fail {
			t.Fatalf("expected failure after editing YAML alone: %+v", got)
		}
		for _, check := range got.Candidates[0].Targets[0].Conditions {
			if check.Condition == "incident" && check.Status == domain.Fail {
				return
			}
		}
		t.Fatalf("missing incident diagnostic: %+v", got)
	})
}
