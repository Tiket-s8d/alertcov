package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"alertcov/internal/domain"
)

type podLabelReader struct {
	rows  []map[string]string
	err   error
	query string
}

func (r *podLabelReader) QueryLabels(_ context.Context, query string, _ time.Time) ([]map[string]string, error) {
	r.query = query
	return r.rows, r.err
}

func TestPodLabelMatching(t *testing.T) {
	now := time.Now()
	w := domain.Workload{Namespace: "online-test", Replicas: 1, Containers: []domain.Container{{Pod: "web-transfers-123", Name: "app"}, {Pod: "web-transfers-123", Name: "sidecar"}}}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{Expression: true}}
	left := `max_over_time(kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff",namespace="online-test"}[5m]) >= 1`
	right := `kube_pod_labels{label_kth_pro_devops_team="money-transfers"} == 1`
	row := func(namespace, team string) map[string]string {
		return map[string]string{"__name__": "kube_pod_labels", "namespace": namespace, "pod": "web-transfers-123", "label_kth_pro_devops_team": team}
	}
	tests := []struct {
		name     string
		modifier string
		rows     []map[string]string
		err      error
		want     domain.Status
	}{
		{"matching team", "pod", []map[string]string{row("online-test", "money-transfers")}, nil, domain.Pass},
		{"matching team namespace", "namespace,pod", []map[string]string{row("online-test", "money-transfers")}, nil, domain.Pass},
		{"different team", "pod", []map[string]string{row("online-test", "other")}, nil, domain.Fail},
		{"missing pod labels", "pod", nil, nil, domain.Unknown},
		{"query unavailable", "pod", nil, errors.New("timeout"), domain.Unknown},
		{"same pod name elsewhere", "pod", []map[string]string{row("online-test", "other"), row("other", "money-transfers")}, nil, domain.Unknown},
		{"other namespace excluded", "namespace,pod", []map[string]string{row("online-test", "other"), row("other", "money-transfers")}, nil, domain.Fail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reader := &podLabelReader{rows: tt.rows, err: tt.err}
			e := Engine{Now: now, Metrics: reader}
			alert := domain.Alert{Name: "custom", Query: left + " and on(" + tt.modifier + ") " + right, Health: "ok", LastEvaluation: now, Interval: time.Minute}
			got := e.Evaluate(context.Background(), w, r, MatchAlerts(r, []domain.Alert{alert}))
			if got.Status != tt.want || got.Candidates[0].Checks[0].Status != domain.Pass {
				t.Fatalf("got %+v, want %s", got, tt.want)
			}
			if !strings.HasPrefix(reader.query, "kube_pod_labels{") || !strings.Contains(reader.query, "web-transfers-123") || strings.Contains(reader.query, "CrashLoopBackOff") {
				t.Fatalf("expected independent label query: %q", reader.query)
			}
			if strings.Contains(reader.query, "namespace=") != strings.Contains(tt.modifier, "namespace") {
				t.Fatalf("unexpected namespace restriction: %q", reader.query)
			}
		})
	}
}

func TestPodLabelMatchBeforeAggregation(t *testing.T) {
	now := time.Now()
	reader := &podLabelReader{rows: []map[string]string{{"__name__": "kube_pod_labels", "pod": "p", "namespace": "ns", "label_team": "payments"}}}
	e := Engine{Now: now, Metrics: reader}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{Expression: true}}
	w := domain.Workload{Namespace: "ns", Replicas: 1, Containers: []domain.Container{{Pod: "p", Name: "app"}}}
	a := domain.Alert{Name: "TeamCrash", Query: `sum by(namespace,pod) (kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"} and on(namespace,pod) kube_pod_labels{label_team="payments"} == 1) > 0`, Health: "ok", LastEvaluation: now, Interval: time.Minute}
	got := e.Evaluate(context.Background(), w, r, MatchAlerts(r, []domain.Alert{a}))
	if got.Status != domain.Pass {
		t.Fatalf("got %+v", got)
	}
}
