package engine

import (
	"context"
	"fmt"
	"testing"
	"time"

	"alertcov/internal/domain"
)

type gateReader map[string][]map[string]string

func (r gateReader) QueryLabels(_ context.Context, query string, _ time.Time) ([]map[string]string, error) {
	rows, ok := r[query]
	if !ok {
		return nil, fmt.Errorf("unexpected query: %s", query)
	}
	return rows, nil
}

func TestLabelGates(t *testing.T) {
	const left = `increase(container_oom_events_total[5m]) > 0`
	const source = `container_oom_events_total{namespace="prod"}`
	const instance = ` and on(instance) node_labels{owner="teamname"}`
	const ns = ` and on(namespace) kube_namespace_labels{label_team="teamname"} == 1`
	rule := domain.Rule{ID: "oom", Semantic: &domain.SemanticSpec{Metric: "container_oom_events_total", Mode: "increase", Window: "5m", Condition: domain.Condition{Operator: ">"}}}
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}}}
	series := func(instance, node string) map[string]string {
		return map[string]string{"__name__": "container_oom_events_total", "namespace": "prod", "pod": "api", "container": "app", "instance": instance, "node": node}
	}
	const node = ` and on(node) kube_node_labels{label_team="teamname"} == 1`
	for _, tc := range []struct {
		name, query string
		rows        []map[string]string
		want        domain.Status
	}{
		{"instance", left + instance, []map[string]string{series("i", "a")}, domain.Pass},
		{"wrong owner", left + instance, []map[string]string{series("j", "a")}, domain.Fail},
		{"missing source", left + instance, nil, domain.Unknown},
		{"missing key", left + instance, []map[string]string{series("", "a")}, domain.Unknown},
		{"missing labels", left + instance, []map[string]string{series("k", "a")}, domain.Unknown},
		{"query error", left + instance, []map[string]string{series("error", "a")}, domain.Unknown},
		{"node", left + node, []map[string]string{series("i", "a")}, domain.Pass},
		{"namespace", left + ns, nil, domain.Pass},
		{"multiple keys", left + ` and on(namespace,instance) owners{owner=~"team.*"}`, []map[string]string{series("i", "a")}, domain.Pass},
		{"same series", left + instance + node, []map[string]string{series("i", "a")}, domain.Pass},
		{"distinct series", left + instance + node, []map[string]string{series("i", "b"), series("j", "a")}, domain.Fail},
		{"lost instance", `sum by(namespace,pod)(increase(container_oom_events_total[5m])) > 0` + instance, []map[string]string{series("i", "a")}, domain.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader := gateReader{
				source:                                         tc.rows,
				`node_labels{instance="i"}`:                    {{"__name__": "node_labels", "instance": "i", "owner": "teamname"}},
				`node_labels{instance="j"}`:                    {{"__name__": "node_labels", "instance": "j", "owner": "other"}},
				`node_labels{instance="k"}`:                    nil,
				`kube_node_labels{node="a"} == 1`:              {{"__name__": "kube_node_labels", "node": "a", "label_team": "teamname"}},
				`kube_node_labels{node="b"} == 1`:              {{"__name__": "kube_node_labels", "node": "b", "label_team": "other"}},
				`kube_namespace_labels{namespace="prod"} == 1`: {{"__name__": "kube_namespace_labels", "namespace": "prod", "label_team": "teamname"}},
				`owners{namespace="prod",instance="i"}`:        {{"__name__": "owners", "namespace": "prod", "instance": "i", "owner": "teamname"}},
			}
			e := Engine{Now: time.Now(), Metrics: reader}
			alert := domain.Alert{Name: "custom", Query: tc.query, Health: "ok", LastEvaluation: e.Now, Interval: time.Minute}
			got := e.Evaluate(t.Context(), w, rule, MatchAlerts(rule, []domain.Alert{alert}))
			if got.Status != tc.want {
				t.Fatalf("want %s, got %+v", tc.want, got)
			}
		})
	}
}
