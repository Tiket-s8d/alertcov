package engine

import (
	"testing"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

func TestMetricNameSelectors(t *testing.T) {
	rule := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{Expression: true}}
	for _, tt := range []struct{ pattern, method string }{
		{"kube_pod_container_status_waiting_reason", "expression"},
		{"^kube_pod_container_status_waiting_reason$", "expression"},
		{"kube_pod_container_status_.*", "expression_hint"},
		{"unrelated_.*", ""},
	} {
		t.Run(tt.pattern, func(t *testing.T) {
			query := `{__name__=~"` + tt.pattern + `",reason="CrashLoopBackOff"} > 0`
			matches := MatchAlerts(rule, []domain.Alert{{Name: "unlisted", Query: query}})
			if tt.method == "" && len(matches) == 0 {
				return
			}
			if len(matches) != 1 || matches[0].method != tt.method {
				t.Fatalf("expected %q, got %+v", tt.method, matches)
			}
		})
	}
}

func TestTimedSignals(t *testing.T) {
	const terminationTimestamp = "kube_pod_container_status_last_terminated_timestamp"
	const restarts = "kube_pod_container_status_restarts_total"
	const deletion = "kube_pod_deletion_timestamp"
	const reason = "kube_pod_container_status_last_terminated_reason"
	const oom = reason + `{reason="OOMKilled"} == 1`
	const recent = " and on(namespace,pod,container) (time() - " + terminationTimestamp + " < 900)"
	counter := domain.SemanticSpec{Mode: "increase", Metric: restarts, Window: "15m", Condition: domain.Condition{Operator: ">=", Value: 3}}
	age := domain.SemanticSpec{Mode: "terminating", Metric: deletion, Condition: domain.Condition{Operator: ">", Value: 900}}
	lastOOM := domain.SemanticSpec{Mode: "recent_oom", Metric: reason, Labels: map[string]string{"reason": "OOMKilled"}, Window: "15m", Condition: domain.Condition{Operator: ">", Value: 0}}
	for _, tt := range []struct {
		name      string
		semantic  domain.SemanticSpec
		query     string
		supported bool
	}{
		{"increase", counter, "increase(" + restarts + "[15m]) >= 3", true},
		{"reversed increase", counter, "3 <= increase(" + restarts + "[900s])", true},
		{"lifetime count", counter, restarts + " >= 3", false},
		{"different window", counter, "increase(" + restarts + "[1h]) >= 3", false},
		{"different threshold", counter, "increase(" + restarts + "[15m]) > 3", false},
		{"age", age, "time() - " + deletion + " > 900", true},
		{"raw timestamp", age, deletion + " > 900", false},
		{"recent OOM", lastOOM, oom + recent, true},
		{"stale reason", lastOOM, oom, false},
		{"incorrect join", lastOOM, oom + " and on(pod) (time() - " + terminationTimestamp + " < 900)", false},
		{"incorrect timestamp", lastOOM, oom + " and on(namespace,pod,container) (time() - " + deletion + " < 900)", false},
		{"unknown timestamp filter", lastOOM, oom + " and on(namespace,pod,container) (time() - " + terminationTimestamp + `{job="other"} < 900)`, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			expr, err := metricsql.Parse(tt.query)
			if err != nil {
				t.Fatal(err)
			}
			result, err := analyzeCondition(expr, tt.semantic, nil, map[string]bool{})
			if (err == nil) != tt.supported {
				t.Fatalf("supported=%v, err=%v", tt.supported, err)
			}
			if tt.supported && !isDirectSource(result.selector, tt.semantic.Metric) {
				t.Fatal("wrong source")
			}
		})
	}
}

func TestPodStateSelectors(t *testing.T) {
	for _, tt := range []struct{ metric, label, state, selector, method string }{
		{"kube_pod_status_phase", "phase", "Pending", `phase="Pending"`, "expression"},
		{"kube_pod_status_phase", "phase", "Pending", `phase="Failed"`, ""},
		{"kube_pod_status_phase", "phase", "Failed", `phase="Pending"`, ""},
		{"kube_pod_status_phase", "phase", "Pending", `phase=~"Pending|Running"`, "expression_hint"},
		{"kube_pod_status_phase", "phase", "Failed", `phase=~"Pending|Failed"`, "expression"},
		{"kube_pod_status_ready", "condition", "false", `condition="false"`, "expression"},
		{"kube_pod_status_ready", "condition", "false", `condition!="true"`, "expression"},
		{"kube_pod_status_ready", "condition", "false", `namespace="staging"`, "expression_hint"},
	} {
		t.Run(tt.state+tt.selector, func(t *testing.T) {
			rule := domain.Rule{Semantic: &domain.SemanticSpec{Metric: tt.metric, Labels: map[string]string{tt.label: tt.state}, Condition: domain.Condition{Operator: ">", Value: 0}}}
			query := tt.metric + "{" + tt.selector + "} > 0"
			matches := MatchAlerts(rule, []domain.Alert{{Name: "custom", Query: query}})
			if len(matches) == 0 && tt.method == "" {
				return
			}
			if len(matches) != 1 || matches[0].method != tt.method {
				t.Fatalf("want %s, got %+v", tt.method, matches)
			}
		})
	}
}
