package engine

import (
	"context"
	"testing"
	"time"

	"alertcov/internal/behavior"
	"alertcov/internal/catalog"
	"alertcov/internal/domain"
)

type testBehaviorRunner struct {
	inputs []behavior.Request
	status domain.Status
}

func (r *testBehaviorRunner) Run(_ context.Context, in behavior.Request) []domain.ConditionFinding {
	r.inputs = append(r.inputs, in)
	return []domain.ConditionFinding{{Condition: "failure", Status: r.status}}
}

func TestBehaviorIgnoresStaticShapeButChecksHealthAndScope(t *testing.T) {
	rule, err := catalog.LoadRule("../../rules/kubernetes.oomkilled.yaml")
	if err != nil {
		t.Fatal(err)
	}
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}}}
	e := Engine{Now: time.Now()}
	const query = `rate(container_oom_events_total[5m]) * 60 > 0`
	if CheckExpression(rule, query) == nil {
		t.Fatal("expected unsupported static expression")
	}
	for _, tc := range []struct {
		name, expr, health string
		behavior, want     domain.Status
		calls              int
	}{
		{"noncanonical", query, "ok", domain.Pass, domain.Pass, 1},
		{"mismatch", query, "ok", domain.Fail, domain.Fail, 1},
		{"tool error", query, "ok", domain.Unknown, domain.Unknown, 1},
		{"unhealthy", query, "err", domain.Pass, domain.Fail, 1},
		{"missing health", query, "", domain.Pass, domain.Unknown, 1},
		{"unknown input", `container_oom_events_total + unknown > 0`, "ok", domain.Pass, domain.Unknown, 0},
		{"excluded", `rate(container_oom_events_total{namespace="dev"}[5m]) * 60 > 0`, "ok", domain.Pass, domain.Fail, 0},
		{"unrelated", `up == 0`, "ok", domain.Pass, domain.Fail, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := domain.Alert{Name: "Custom", Query: tc.expr, Labels: map[string]string{"coverage_rule": rule.ID}, Health: tc.health, LastEvaluation: e.Now, Interval: time.Minute}
			plan := PrepareBehavior(rule, domain.Inventory{Alerts: []domain.Alert{a}})
			runner := &testBehaviorRunner{status: tc.behavior}
			got := e.EvaluateBehavior(t.Context(), w, plan, runner, nil)
			if got.Status != tc.want || len(runner.inputs) != tc.calls {
				t.Fatalf("got %+v, calls=%d", got, len(runner.inputs))
			}
			if len(runner.inputs) > 0 && runner.inputs[0].Alert.Query != tc.expr {
				t.Fatal("expression rewritten")
			}
		})
	}
}

func TestBehaviorUsesActualJoinLabels(t *testing.T) {
	profile, rules, err := catalog.Load("../../rules", "../../profiles/kubernetes-full.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := rules[1]
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}}, Pods: map[string]domain.PodContext{"api": {Labels: map[string]string{"owner": "pay"}}}}
	source := `container_oom_events_total{namespace="prod"}`
	gate := `node_labels{instance="shared"}`
	reader := gateReader{
		source: {{"__name__": "container_oom_events_total", "namespace": "prod", "pod": "api", "container": "app", "instance": "shared"}},
		gate:   {{"__name__": "node_labels", "instance": "shared", "owner": "pay"}},
	}
	e := Engine{Now: time.Now(), Metrics: reader, LabelMappings: profile.LabelMappings}
	a := domain.Alert{Name: "OOM", Query: `rate(container_oom_events_total[5m]) * 60 > 0 and on(instance) node_labels{owner="pay"}`, Health: "ok", LastEvaluation: e.Now, Interval: time.Minute}
	plan := PrepareBehavior(r, domain.Inventory{Alerts: []domain.Alert{a}})
	check := func(want domain.Status) {
		t.Helper()
		runner := &testBehaviorRunner{status: domain.Pass}
		got := e.EvaluateBehavior(t.Context(), w, plan, runner, nil)
		if got.Status != want {
			t.Fatalf("want %s, got %+v", want, got)
		}
		if want == domain.Pass {
			req := runner.inputs[0]
			if req.Labels["instance"] != "shared" || req.Gates["node_labels"]["owner"] != "pay" {
				t.Fatalf("%+v", req)
			}
		} else if len(runner.inputs) > 0 {
			t.Fatal("ran tool without resolved scope")
		}
	}
	check(domain.Pass)
	w.Pods["api"].Labels["owner"] = "shop"
	check(domain.Unknown)
	reader[gate][0]["owner"] = "shop"
	check(domain.Fail)
	delete(reader, source)
	check(domain.Unknown)
}
