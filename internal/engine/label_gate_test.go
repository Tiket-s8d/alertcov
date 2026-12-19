package engine

import (
	"context"
	"fmt"
	"strings"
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

func TestNodeAndPodEvidence(t *testing.T) {
	now := time.Now()
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}},
		Pods: map[string]domain.PodContext{"api": {
			UID: "uid-a", NodeName: "worker-1",
			Labels:     map[string]string{"owner": "red", "example.org/team-name": "red"},
			NodeLabels: map[string]string{"owner": "blue", "ops.io/team": "red"},
		}},
	}
	r := domain.Rule{ID: "kubernetes.crashloop"}
	const source = `kube_pod_container_status_waiting_reason{namespace="prod",reason="CrashLoopBackOff"}`
	const node = ` and on(instance) node_labels{owner="blue"}`
	const pod = ` and on(pod) kube_pod_labels{label_example_org_team_name="blue"} == 1`
	for _, tt := range []struct {
		name, gate, instance, right string
		want                        domain.Status
		message                     string
	}{
		{"instance owner conflicts with Pod", node, "a", "blue", domain.Unknown, `Kubernetes Pod owner="red"`},
		{"owner excluded", node, "a", "red", domain.Fail, `actual="red"`},
		{"missing owner series", node, "a", "", domain.Unknown, `no matching series for instance="a"`},
		{"missing instance", node, "", "blue", domain.Unknown, `source series missing join key "instance"`},
		{"node name", ` and on(node) kube_node_labels{label_ops_io_team="blue"} == 1`, "a", "blue", domain.Unknown, `Kubernetes Node ops.io/team="red"`},
		{"pod conflict", pod, "a", "blue", domain.Unknown, `Kubernetes Pod example.org/team-name="red"`},
		{"pod excluded", pod, "a", "red", domain.Fail, `actual="red"`},
		{"missing pod series", pod, "a", "", domain.Unknown, "metric unconfirmed"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			reader := gateReader{
				source:                             {{"__name__": metric, "namespace": "prod", "pod": "api", "container": "app", "reason": "CrashLoopBackOff", "node": "worker-1", "instance": tt.instance}},
				`node_labels{instance="a"}`:        nil,
				`kube_pod_labels{pod=~"api"} == 1`: nil,
			}
			if tt.right != "" {
				reader[`node_labels{instance="a"}`] = []map[string]string{{"__name__": "node_labels", "instance": "a", "owner": tt.right}}
				reader[`kube_node_labels{node="worker-1"} == 1`] = []map[string]string{{"__name__": "kube_node_labels", "node": "worker-1", "label_ops_io_team": tt.right}}
				reader[`kube_pod_labels{pod=~"api"} == 1`] = []map[string]string{{"__name__": "kube_pod_labels", "pod": "api", "namespace": "prod", "label_example_org_team_name": tt.right}}
			}
			e := Engine{Now: now, Metrics: reader, LabelMappings: []domain.LabelMapping{{Metric: "node_labels", Label: "owner", Source: "pod", Key: "owner"}}}
			a := domain.Alert{Name: "custom", Query: metric + `{reason="CrashLoopBackOff"} > 0` + tt.gate, Health: "ok", LastEvaluation: now, Interval: time.Minute}
			got := e.Evaluate(t.Context(), w, r, MatchAlerts(r, []domain.Alert{a}))
			target := got.Candidates[0].Targets[0]
			if got.Status != tt.want || target.Node != "worker-1" || !strings.Contains(fmt.Sprint(target.Conditions), tt.message) {
				t.Fatalf("want %s with %q, got %s %+v", tt.want, tt.message, got.Status, target.Conditions)
			}
		})
	}
}

func TestPodOwnersOnSharedNode(t *testing.T) {
	const source = `container_oom_events_total{namespace="prod"}`
	const left = `increase(container_oom_events_total[5m]) > 0`
	now := time.Now()
	w := domain.Workload{Namespace: "prod", Replicas: 2, Pods: map[string]domain.PodContext{}}
	rows := gateReader{`node_labels{instance="shared"}`: {{"__name__": "node_labels", "instance": "shared", "owner": "pay"}}}
	const podQuery = `kube_pod_labels{pod=~"api-a|api-b",namespace="prod"} == 1`
	for _, item := range []struct{ pod, owner string }{{"api-a", "pay"}, {"api-b", "shop"}} {
		w.Containers = append(w.Containers, domain.Container{Pod: item.pod, Name: "app"})
		w.Pods[item.pod] = domain.PodContext{NodeName: "worker", Labels: map[string]string{"owner": item.owner}, NodeLabels: map[string]string{"owner": "pay"}}
		rows[source] = append(rows[source], map[string]string{"__name__": "container_oom_events_total", "namespace": "prod", "pod": item.pod, "container": "app", "instance": "shared"})
		rows[podQuery] = append(rows[podQuery], map[string]string{"__name__": "kube_pod_labels", "namespace": "prod", "pod": item.pod, "label_owner": item.owner})
	}
	e := Engine{Now: now, Metrics: rows, LabelMappings: []domain.LabelMapping{{Metric: "node_labels", Label: "owner", Source: "pod", Key: "owner"}}}
	r := domain.Rule{ID: "kubernetes.oomkilled", Semantic: &domain.SemanticSpec{Metric: "container_oom_events_total", Mode: "increase", Window: "5m", Condition: domain.Condition{Operator: ">"}}}
	for _, tc := range []struct {
		gate string
		want domain.Status
	}{
		{` and on(namespace,pod) kube_pod_labels{label_owner="pay"} == 1`, domain.Fail},
		{` and on(instance) node_labels{owner="pay"}`, domain.Unknown},
	} {
		a := domain.Alert{Name: "OOM", Query: left + tc.gate, Health: "ok", LastEvaluation: now, Interval: time.Minute}
		s := e.Evaluate(t.Context(), w, r, MatchAlerts(r, []domain.Alert{a}))
		targets := s.Candidates[0].Targets
		if s.Status != tc.want || len(targets) != 2 || targets[0].Scope != domain.Pass || targets[1].Scope != tc.want || !strings.Contains(fmt.Sprint(targets[1].Conditions), `Kubernetes Pod owner="shop"`) {
			t.Errorf("%s: got %+v", tc.gate, s)
		}
	}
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
