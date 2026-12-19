package engine

import (
	"context"
	"testing"
	"time"

	"alertcov/internal/catalog"
	"alertcov/internal/domain"
)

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
			switch rule.ID {
			case "kubernetes.oomkilled":
				for _, tc := range []struct {
					query  string
					status domain.Status
				}{
					{`increase(container_oom_events_total[5m]) > 0`, domain.Pass},
					{`sum by(namespace,pod) (increase(container_oom_events_total[15m])) > 0`, domain.Pass},
					{`increase(container_oom_events_total{namespace="other"}[5m]) > 0`, domain.Fail},
					{`container_oom_events_total > 0`, domain.Unknown},
					{`increase(container_oom_events_total[1h]) > 0`, domain.Unknown},
					{`increase(container_oom_events_total[5m]) > 1`, domain.Unknown},
				} {
					alert := alerts[0]
					alert.Query = tc.query
					got := e.Evaluate(context.Background(), w, rule, MatchAlerts(rule, []domain.Alert{alert}))
					if got.Status != tc.status || len(got.Candidates) != 1 {
						t.Errorf("%s: expected %s, got %+v", tc.query, tc.status, got)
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
