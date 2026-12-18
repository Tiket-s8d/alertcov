package engine

import (
	"context"
	"testing"
	"time"

	"alertcov/internal/domain"
)

func TestCrashloopCoverage(t *testing.T) {
	now := time.Now()
	e := Engine{Now: now}
	w := domain.Workload{Namespace: "production", Replicas: 1, Containers: []domain.Container{{Pod: "payment-123", Name: "app"}, {Pod: "payment-123", Name: "sidecar"}}}
	r := domain.Rule{ID: "kubernetes.crashloop", Match: domain.Match{AlertNames: []string{"Crash"}}}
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
		{"recording", []domain.Alert{alert("recorded_crashloop > 0")}, domain.Unknown},
		{"stale", []domain.Alert{stale}, domain.Fail},
		{"missing", nil, domain.Fail},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := e.Evaluate(context.Background(), w, r, tt.alerts)
			if got.Status != tt.want {
				t.Fatalf("got %s, want %s: %+v", got.Status, tt.want, got)
			}
		})
	}
}
