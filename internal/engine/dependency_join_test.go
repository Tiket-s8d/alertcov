package engine

import (
	"testing"

	"alertcov/internal/domain"
)

func TestConfiguredDependencyJoins(t *testing.T) {
	join := " and on(namespace,pod) "
	rule := domain.Rule{ID: "custom", Semantic: &domain.SemanticSpec{
		Metric: "primary_signal", Mode: "binary", Condition: domain.Condition{Operator: "==", Value: 1},
		Dependencies: []domain.Dependency{
			{On: []string{"namespace", "pod"}, AnyOf: []domain.DependencySignal{
				{Metric: "clock_signal", Function: "age", Condition: domain.Condition{Operator: "<", Value: 60}},
			}},
			{On: []string{"namespace", "pod"}, AnyOf: []domain.DependencySignal{
				{Metric: "count_signal", Function: "increase", Window: "5m", Condition: domain.Condition{Operator: ">", Value: 0}, Labels: map[string]string{"kind": "error"}},
				{Metric: "other_signal", Function: "raw", Condition: domain.Condition{Operator: ">", Value: 2}},
			}},
		},
	}}
	const primary = `primary_signal{namespace="prod"} == 1`
	const age = `time() - clock_signal < 60`
	const count = `increase(count_signal{kind="error"}[5m]) > 0`
	const other = `other_signal > 2`
	for _, query := range []string{
		primary + join + age + join + count,
		count + join + "(" + age + join + primary + ")",
		"(" + age + join + other + ")" + join + primary,
		primary + join + "(" + count + join + age + ")",
	} {
		if err := CheckExpression(rule, query); err != nil {
			t.Errorf("expected match for %s: %v", query, err)
		}
	}
	for _, query := range []string{
		primary + join + age,
		primary + join + age + join + `increase(count_signal{kind="other"}[5m]) > 0`,
		primary + join + age + join + `increase(count_signal{kind="error"}[1h]) > 0`,
		primary + join + age + " and on(pod) " + count,
		primary + join + age + join + `sum by(namespace)(increase(count_signal{kind="error"}[5m])) > 0`,
	} {
		if err := CheckExpression(rule, query); err == nil {
			t.Errorf("unexpected match for %s", query)
		}
	}
}

func TestJoinPreservesLeftOperandIdentity(t *testing.T) {
	rule := domain.Rule{ID: "custom", Semantic: &domain.SemanticSpec{
		Metric: "score", Mode: "raw", Condition: domain.Condition{Operator: ">"},
	}}
	if CheckExpression(rule, "sum by(namespace)(score) > 0") == nil {
		t.Fatal("accepted a result without a Pod identity")
	}
	rule.Semantic.Dependencies = []domain.Dependency{
		{On: []string{"instance"}, AnyOf: []domain.DependencySignal{{Metric: "load", Function: "raw", Condition: domain.Condition{Operator: ">"}}}},
		{On: []string{"instance"}, AnyOf: []domain.DependencySignal{{Metric: "queue", Function: "raw", Condition: domain.Condition{Operator: ">"}}}},
	}
	const node = "sum by(instance)(load) > 0"
	const join = " and on(instance) "
	if err := CheckExpression(rule, "score > 0"+join+"("+node+join+"queue > 0)"); err != nil {
		t.Fatal(err)
	}
	if CheckExpression(rule, node+join+"(score > 0"+join+"queue > 0)") == nil {
		t.Fatal("accepted a result with only instance on its left operand")
	}
}
