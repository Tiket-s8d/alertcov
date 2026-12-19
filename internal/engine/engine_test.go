package engine

import (
	"context"
	"testing"
	"time"

	"alertcov/internal/domain"
)

const metric = "kube_pod_container_status_waiting_reason"

func TestCrashloopCoverage(t *testing.T) {
	now := time.Now()
	e := Engine{Now: now}
	w := domain.Workload{Namespace: "production", Replicas: 1, Containers: []domain.Container{{Pod: "payment-123", Name: "app"}, {Pod: "payment-123", Name: "sidecar"}}}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{AlertNames: []string{"Crash"}, Expression: true}}
	alert := func(query string) domain.Alert {
		return domain.Alert{Name: "Crash", Query: query, Health: "ok", LastEvaluation: now, Interval: time.Minute}
	}
	base := metric + `{reason="CrashLoopBackOff"`
	stale := alert(base + `} > 0`)
	stale.LastEvaluation = now.Add(-10 * time.Minute)
	tests := []struct {
		name   string
		alerts []domain.Alert
		want   domain.Status
	}{
		{"global", []domain.Alert{alert("max_over_time(" + base + `}[5m]) >= 1`)}, domain.Pass},
		{"namespace exclusion", []domain.Alert{alert(base + `,namespace!="production"} > 0`)}, domain.Fail},
		{"regexp exclusion", []domain.Alert{alert(base + `,namespace!~"prod.*"} > 0`)}, domain.Fail},
		{"partial", []domain.Alert{alert(base + `,container="app"} > 0`)}, domain.Fail},
		{"combined", []domain.Alert{alert(base + `,container="app"} > 0`), alert(base + `,container="sidecar"} == 1`)}, domain.Pass},
		{"external label", []domain.Alert{alert(base + `,team="payments"} > 0`)}, domain.Unknown},
		{"join", []domain.Alert{alert(base + `} * on(pod) group_left() info > 0`)}, domain.Unknown},
		{"boolean", []domain.Alert{alert(base + `} > bool 0`)}, domain.Unknown},
		{"name alone with missing recording", []domain.Alert{alert("recorded_crashloop > 0")}, domain.Fail},
		{"stale", []domain.Alert{stale}, domain.Fail},
		{"missing", nil, domain.Fail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.Evaluate(context.Background(), w, r, MatchAlerts(r, tt.alerts))
			if got.Status != tt.want {
				t.Fatalf("got %s, want %s: %+v", got.Status, tt.want, got)
			}
		})
	}
}

func TestLegacyCrashLoopAlwaysChecksQuery(t *testing.T) {
	e := Engine{Now: time.Now()}
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}}}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{Labels: map[string]string{"coverage_rule": "kubernetes.crashloop"}}}
	for _, tc := range []struct {
		query string
		want  domain.Status
	}{
		{metric + `{reason="CrashLoopBackOff"} > 0`, domain.Pass},
		{metric + `{reason="CrashLoopBackOff"} == 0`, domain.Unknown},
		{metric + `{reason="ImagePullBackOff"} > 0`, domain.Fail},
		{metric + `{reason="CrashLoopBackOff",namespace="other"} > 0`, domain.Fail},
		{`up == 0`, domain.Fail},
		{`broken(`, domain.Fail},
	} {
		for _, labels := range []map[string]string{nil, r.Match.Labels} {
			a := domain.Alert{Name: "custom", Query: tc.query, Labels: labels, Health: "ok", LastEvaluation: e.Now, Interval: time.Minute}
			got := e.Evaluate(t.Context(), w, r, MatchAlerts(r, []domain.Alert{a}))
			if got.Status != tc.want || got.Candidates[0].Checks[0].Status != tc.want {
				t.Errorf("query %q labels %v: got %+v, want %s", tc.query, labels, got, tc.want)
			}
		}
	}
}

func TestCandidateFilteringByWorkload(t *testing.T) {
	reader := &podLabelReader{}
	e := Engine{Now: time.Now(), Metrics: reader, ClusterLabel: "cluster"}
	r := domain.Rule{ID: "kubernetes.oomkilled", Semantic: &domain.SemanticSpec{
		Metric: "container_oom_events_total", Mode: "increase", Window: "5m", Condition: domain.Condition{Operator: ">"},
	}}
	w := domain.Workload{Cluster: "east", Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}, {Pod: "api", Name: "proxy"}}}
	alert := func(name, filters string) domain.Alert {
		return domain.Alert{Name: name, Query: "increase(container_oom_events_total{" + filters + "}[5m]) > 0", Health: "ok", LastEvaluation: e.Now, Interval: time.Minute}
	}
	foreign := alert("stage", `namespace="stage"`)
	foreign.Query += ` and on(instance) node_labels{owner="team"}`
	gate := alert("foreign gate", "")
	gate.Query += ` and on(namespace) kube_namespace_labels{namespace="stage"}`
	unsupported := alert("other window", `namespace="stage"`)
	unsupported.Query = `increase(container_oom_events_total{namespace="stage"}[1h]) > 0`
	excluded := []domain.Alert{
		foreign, gate, unsupported,
		alert("regex", `namespace=~"stage|dev"`),
		alert("negative", `namespace!="prod"`),
		alert("negative regex", `namespace!~"prod.*"`),
		alert("cluster", `cluster="west"`),
		alert("pod", `pod="other"`),
		alert("container", `container="other"`),
	}
	got := e.Evaluate(t.Context(), w, r, MatchAlerts(r, excluded))
	if got.Status != domain.Fail || len(got.Candidates) != 1 || got.Candidates[0].Alert != "" || got.Candidates[0].Checks[0].Status != domain.Fail || reader.query != "" {
		t.Fatalf("expected no applicable candidates or queries, got %+v query %q", got, reader.query)
	}
	alerts := append(excluded, alert("partial", `namespace=~"prod|qa",container="app"`), alert("global", ""), alert("unknown", `team="test"`))
	matches := MatchAlerts(r, alerts)
	got = e.Evaluate(t.Context(), w, r, matches)
	if got.Status != domain.Pass || len(got.Candidates) != 3 || got.Candidates[0].Alert != "partial" || got.Candidates[1].Alert != "global" || got.Candidates[2].Alert != "unknown" || reader.query == "" {
		t.Fatalf("unexpected prod candidates: %+v", got)
	}
	w.Namespace = "stage"
	got = e.Evaluate(t.Context(), w, r, matches)
	if got.Candidates[0].Alert != "stage" {
		t.Fatalf("expected stage candidate: %+v", got)
	}
}

func TestExpressionMatching(t *testing.T) {
	now := time.Now()
	e := Engine{Now: now}
	w := domain.Workload{Namespace: "production", Replicas: 1, Containers: []domain.Container{{Pod: "payment-123", Name: "app"}}}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{AlertNames: []string{"Crash"}, Expression: true}}
	base := metric + `{reason="CrashLoopBackOff"}`
	tests := []struct {
		name   string
		query  string
		want   domain.Status
		method string
	}{
		{"custom name", base + " > 0", domain.Pass, "expression"},
		{"regexp reason", metric + `{reason=~"CrashLoopBackOff|Error"} >= 1`, domain.Pass, "expression"},
		{"rollup", "max_over_time(" + base + "[5m]) >= 1", domain.Pass, "expression"},
		{"max aggregation", "max by(namespace,pod) (max_over_time(" + base + "[5m])) >= 1", domain.Pass, "expression"},
		{"sum aggregation", "sum by(namespace,pod) (" + base + ") > 0", domain.Pass, "expression"},
		{"namespace exclusion", metric + `{reason="CrashLoopBackOff",namespace!="production"} > 0`, domain.Fail, ""},
		{"unrelated reason", metric + `{reason="ImagePullBackOff"} > 0`, domain.Fail, ""},
		{"excluded reason", metric + `{reason!="CrashLoopBackOff"} > 0`, domain.Fail, ""},
		{"unrelated metric", `other_metric{reason="CrashLoopBackOff"} > 0`, domain.Fail, ""},
		{"join", base + " * on(pod) group_left() info > 0", domain.Unknown, "expression_hint"},
		{"bool comparison", base + " > bool 0", domain.Unknown, "expression_hint"},
		{"incompatible threshold", base + " == 0", domain.Unknown, "expression_hint"},
		{"sum exact threshold", "sum by(namespace,pod) (" + base + ") == 1", domain.Unknown, "expression_hint"},
		{"global aggregation", "sum(" + base + ") > 0", domain.Unknown, "expression_hint"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			alert := domain.Alert{Name: "ArbitraryAlertName", Query: tt.query, Health: "ok", LastEvaluation: now, Interval: time.Minute}
			matches := MatchAlerts(r, []domain.Alert{alert})
			got := e.Evaluate(context.Background(), w, r, matches)
			if got.Status != tt.want || got.Candidates[0].MatchMethod != tt.method {
				t.Fatalf("got %+v, want %s via %q", got, tt.want, tt.method)
			}
		})
	}
}

func TestRecordingRuleAnalysis(t *testing.T) {
	now := time.Now()
	e := Engine{Now: now}
	w := domain.Workload{Namespace: "production", Replicas: 1, Containers: []domain.Container{{Pod: "payment-123", Name: "app"}}}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{AlertNames: []string{"Crash"}, Expression: true}}
	raw := metric + `{reason="CrashLoopBackOff"}`
	recording := func(name, query string) domain.Alert {
		return domain.Alert{Name: name, Query: query, Health: "ok", LastEvaluation: now, Interval: time.Minute}
	}
	base := recording("pod:crashloop:max", "max by(namespace,pod) ("+raw+")")
	chain := recording("pod:crashloop:sum", "sum by(namespace,pod) (pod:crashloop:max)")
	stale := base
	stale.LastEvaluation = now.Add(-10 * time.Minute)
	tests := []struct {
		name       string
		query      string
		recordings []domain.Alert
		want       domain.Status
	}{
		{"direct recording", base.Name + " > 0", []domain.Alert{base}, domain.Pass},
		{"chain", chain.Name + " >= 1", []domain.Alert{chain, base}, domain.Pass},
		{"namespace filter", base.Name + `{namespace!="production"} > 0`, []domain.Alert{base}, domain.Fail},
		{"lost label", base.Name + `{container="app"} > 0`, []domain.Alert{base}, domain.Unknown},
		{"unhealthy dependency", base.Name + " > 0", []domain.Alert{stale}, domain.Fail},
		{"ambiguous definitions", base.Name + " > 0", []domain.Alert{base, base}, domain.Unknown},
		{"unsupported sum comparison", chain.Name + " == 1", []domain.Alert{base, chain}, domain.Unknown},
		{"unrelated recording", "other:count > 0", []domain.Alert{recording("other:count", "other_metric")}, domain.Fail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := recording("ArbitraryAlert", tt.query)
			got := e.Evaluate(context.Background(), w, r, MatchAlerts(r, []domain.Alert{a}, tt.recordings...))
			if got.Status != tt.want {
				t.Fatalf("got %+v; want %s", got, tt.want)
			}
			if tt.want == domain.Pass && got.Candidates[0].MatchMethod != "recording_rule" {
				t.Fatalf("missing recording provenance: %+v", got)
			}
		})
	}
	cycle := []domain.Alert{recording("first", "second"), recording("second", "first")}
	known := recording("Crash", "first > 0")
	got := e.Evaluate(context.Background(), w, r, MatchAlerts(r, []domain.Alert{known}, cycle...))
	// The cycle contains no path to the required metric. Its alert name
	// must not make it a candidate for this specific failure.
	if got.Status != domain.Fail || got.Candidates[0].Alert != "" {
		t.Fatalf("cycle: %+v", got)
	}
}

func TestConfiguredSemanticDefinition(t *testing.T) {
	now := time.Now()
	e := Engine{Now: now}
	r := domain.Rule{ID: "kubernetes.crashloop", Semantic: &domain.SemanticSpec{
		Metric: "custom_container_failure", Labels: map[string]string{"state": "failed"}, Condition: domain.Condition{Operator: ">=", Value: 1},
	}}
	w := domain.Workload{Namespace: "production", Replicas: 1, Containers: []domain.Container{{Pod: "p", Name: "app"}}}
	a := domain.Alert{Name: "Custom", Query: `0 < custom_container_failure{state="failed"}`, Health: "ok", LastEvaluation: now, Interval: time.Minute}
	got := e.Evaluate(context.Background(), w, r, MatchAlerts(r, []domain.Alert{a}))
	if got.Status != domain.Pass {
		t.Fatalf("configured semantic not applied: %+v", got)
	}
}

func TestAndVectorMatchingConflict(t *testing.T) {
	now := time.Now()
	e := Engine{Now: now}
	w := domain.Workload{Namespace: "online-test", Replicas: 1, Containers: []domain.Container{{Pod: "web-transfers-569b449d49-lclzh", Name: "web-transfers"}}}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{AlertNames: []string{"devopsdp:NamespaceCrashLooping"}, Expression: true}}
	left := `(sum by (namespace) (kube_pod_container_status_waiting_reason{namespace=~"online-test|qp|online-staging",reason="CrashLoopBackOff"}) > 0)`
	right := `(count(kube_pod_labels{label_kth_pro_devops_team="money-transfers",namespace=~"online-test|qp|online-staging"}) > 0)`
	for _, tt := range []struct {
		modifier string
		want     domain.Status
	}{
		{" and ", domain.Fail},
		{" and on(namespace) ", domain.Fail},
		{" and on() ", domain.Unknown},
		{" and ignoring(namespace) ", domain.Unknown},
	} {
		t.Run(tt.modifier, func(t *testing.T) {
			a := domain.Alert{Name: "devopsdp:NamespaceCrashLooping", Query: left + tt.modifier + right, Health: "ok", LastEvaluation: now, Interval: time.Minute}
			got := e.Evaluate(context.Background(), w, r, MatchAlerts(r, []domain.Alert{a}))
			if got.Status != tt.want || got.Candidates[0].Checks[1].Status != tt.want {
				t.Fatalf("got %+v, want %s", got, tt.want)
			}
		})
	}
}
