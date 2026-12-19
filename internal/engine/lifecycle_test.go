package engine

import (
	"context"
	"testing"
	"time"

	"alertcov/internal/catalog"
	"alertcov/internal/domain"
)

func TestOOMCounterRecording(t *testing.T) {
	e := Engine{Now: time.Now()}
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}}}
	r := domain.Rule{ID: "kubernetes.oomkilled", Semantic: &domain.SemanticSpec{Metric: "container_oom_events_total", Mode: "increase", Window: "5m", Condition: domain.Condition{Operator: ">"}}}
	a := domain.Alert{Name: "Custom", Query: `pod:oom:5m{namespace="prod"} > 0`, Labels: map[string]string{"coverage_rule": r.ID}, Health: "ok", LastEvaluation: e.Now, Interval: time.Minute}
	for _, tc := range []struct {
		expr, health string
		want         domain.Status
	}{
		{`sum by(namespace,pod) (increase(container_oom_events_total[5m]))`, "ok", domain.Pass},
		{`increase(container_oom_events_total[5m])`, "err", domain.Fail},
		{`increase(container_oom_events_total[1h])`, "ok", domain.Unknown},
		{`container_oom_events_total`, "ok", domain.Unknown},
		{`increase(container_oom_events_total{namespace="stage"}[5m])`, "ok", domain.Fail},
		{`increase(other_counter[5m])`, "ok", domain.Fail},
	} {
		record := domain.Alert{Name: "pod:oom:5m", Query: tc.expr, Health: tc.health, LastEvaluation: e.Now, Interval: time.Minute}
		got := e.Evaluate(t.Context(), w, r, MatchAlerts(r, []domain.Alert{a}, record))
		if got.Status != tc.want || (tc.want == domain.Pass && got.Candidates[0].MatchMethod != "recording_rule") {
			t.Errorf("record %q health %s: expected %s, got %+v", tc.expr, tc.health, tc.want, got)
		}
	}
}

func TestFullProfile(t *testing.T) {
	_, rules, err := catalog.Load("../../rules", "../../profiles/kubernetes-full.yaml")
	if err != nil || len(rules) != 11 {
		t.Fatalf("catalog: %d, %v", len(rules), err)
	}
	e := Engine{Now: time.Now()}
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "api", Name: "app"}, {Pod: "api", Name: "proxy"}}, InitContainers: []domain.Container{{Pod: "api", Name: "setup", Init: true}}, FailedPods: []string{"old"}, DeletingPods: []string{"deleting"}}
	queries := []string{
		`{__name__=~"kube_pod_container_status_waiting_reason",reason="CrashLoopBackOff"} > 0`,
		`(kube_pod_container_status_last_terminated_reason{reason="OOMKilled"} > 0) and on(namespace,pod,container) (time() - kube_pod_container_status_last_terminated_timestamp < 900)`,
		`increase(kube_pod_container_status_restarts_total[15m]) >= 3`,
		`kube_pod_container_status_waiting_reason{reason=~"ErrImagePull|ImagePullBackOff"} == 1`,
		`kube_pod_container_status_waiting_reason{reason="CreateContainerError"} == 1`,
		`kube_pod_container_status_waiting_reason{reason="CreateContainerConfigError"} == 1`,
		`kube_pod_status_ready{condition="false"} == 1`,
		`kube_pod_status_phase{phase="Pending"} > 0`,
		`kube_pod_status_unschedulable > 0`,
		`kube_pod_init_container_status_waiting_reason{reason=~"CrashLoopBackOff|ImagePullBackOff|CreateContainerConfigError"} > 0`,
		`time() - kube_pod_deletion_timestamp > 900`,
		`kube_pod_status_phase{phase="Failed"} == 1`,
	}
	var alerts []domain.Alert
	for _, q := range queries {
		alerts = append(alerts, domain.Alert{Name: "custom", Query: q, Health: "ok", LastEvaluation: e.Now, Interval: time.Minute})
	}
	for _, rule := range rules {
		t.Run(rule.ID, func(t *testing.T) {
			matches := MatchAlerts(rule, alerts)
			got := e.Evaluate(context.Background(), w, rule, matches)
			if got.Status != domain.Pass {
				t.Fatalf("%+v", got)
			}
			// Old profiles can declare both a name and an output label.
			// Neither one may add a candidate for an unrelated expression.
			legacy := rule
			legacy.Match = domain.Match{AlertNames: []string{"ExpectedName"}, Labels: map[string]string{"coverage_rule": rule.ID}}
			for _, metadata := range []domain.Alert{
				{Name: "ExpectedName"}, {Name: "Custom", Labels: legacy.Match.Labels},
			} {
				metadata.Query = "up == 0"
				metadata.Health, metadata.LastEvaluation, metadata.Interval = "ok", e.Now, time.Minute
				rejected := e.Evaluate(t.Context(), w, legacy, MatchAlerts(legacy, []domain.Alert{metadata}))
				if rejected.Status != domain.Fail || rejected.Candidates[0].Checks[0].Status != domain.Fail {
					t.Fatalf("metadata accepted unrelated expression: %+v", rejected)
				}
			}
			if result := e.Evaluate(t.Context(), w, legacy, MatchAlerts(legacy, alerts)); result.Status != domain.Pass {
				t.Fatalf("legacy metadata restricted expression matching: %+v", result)
			}
			switch rule.ID {
			case "kubernetes.oomkilled":
				for _, tc := range []struct {
					query  string
					status domain.Status
				}{
					{`increase(container_oom_events_total[5m]) > 0`, domain.Pass},
					{`increase(container_oom_events_total[10m]) >= 1`, domain.Pass},
					{`0 < rate(container_oom_events_total{container!="POD"}[300s])`, domain.Pass},
					{`max by (pod,namespace) (rate(container_oom_events_total[15m])) > 0`, domain.Pass},
					{`increase(container_oom_events_total[5m]) >= 0`, domain.Unknown},
					{`increase(container_oom_events_total[5m]) > bool 0`, domain.Unknown},
					{`rate(container_oom_events_total[5m]) >= 1`, domain.Unknown},
					{`increase(container_oom_events_total[5m] offset 1h) > 0`, domain.Unknown},
					{`sum by(namespace,pod) (increase(container_oom_events_total[15m])) > 0`, domain.Pass},
					{`increase(container_oom_events_total{namespace="other"}[5m]) > 0`, domain.Fail},
					{`container_oom_events_total > 0`, domain.Unknown},
					{`increase(container_oom_events_total[1h]) > 0`, domain.Unknown},
					{`increase(container_oom_events_total[5m]) > 1`, domain.Unknown},
				} {
					alert := alerts[0]
					alert.Query = tc.query
					for _, labels := range []map[string]string{nil, legacy.Match.Labels, {"coverage_rule": "other"}} {
						alert.Labels = labels
						got := e.Evaluate(t.Context(), w, legacy, MatchAlerts(legacy, []domain.Alert{alert}))
						if got.Status != tc.status || len(got.Candidates) != 1 || got.Candidates[0].Checks[0].Status != tc.status {
							t.Errorf("%s (%v): expected %s, got %+v", tc.query, labels, tc.status, got)
						}
					}
				}
			case "kubernetes.init_container_failed":
				without := w
				without.InitContainers = nil
				if e.Evaluate(context.Background(), without, rule, matches).Status != domain.Skipped {
					t.Fatal("expected skip")
				}
			case "kubernetes.container_start_failed":
				if e.Evaluate(context.Background(), w, rule, matches[:1]).Status != domain.Fail {
					t.Fatal("partial reason coverage")
				}
			case "kubernetes.pod_failed", "kubernetes.pod_terminating":
				if len(got.Candidates[0].Targets) != 2 {
					t.Fatal("expected active and lifecycle pod")
				}
			}
		})
	}
}
