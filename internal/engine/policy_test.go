package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"alertcov/internal/catalog"
	"alertcov/internal/domain"
)

// A scenario outside the built-in catalog must use the same matcher and
// live audit path as the shipped Kubernetes scenarios.
func TestCustomPolicy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "custom.yaml")
	body := `id: custom
name: Queue backlog
severity: warning
scope: {resource: pod}
checks: [alert_exists, alert_scope, alert_health]
detect:
  any_of:
    - metric: queue_backlog
      functions: {any_of: [min_over_time, avg_over_time]}
      window: {min: 1m, max: 15m}
      condition: {operator: ">", value: 100}
    - metric: queue_stalled
      labels: {state: stuck}
      healthy_labels: {state: running}
      condition: {operator: ">", value: 0}
    - metric: queue_error
      condition: {operator: "==", value: 1}
      requires: {metric: queue_error_time, max_age: 3m, on: [namespace, pod]}
`
	if err := os.WriteFile(path, []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	r, err := catalog.LoadRule(path)
	if err != nil {
		t.Fatal(err)
	}
	e := Engine{Now: time.Now()}
	w := domain.Workload{Namespace: "prod", Replicas: 1, Containers: []domain.Container{{Pod: "worker", Name: "app"}}}
	for _, tc := range []struct {
		query string
		want  domain.Status
	}{
		{`avg_over_time(queue_backlog[7m]) > 100`, domain.Pass},
		{`100 < min_over_time(queue_backlog[1m])`, domain.Pass},
		{`avg_over_time(queue_backlog[900s]) > 100`, domain.Pass},
		{`avg_over_time(queue_backlog{namespace="stage"}[7m]) > 100`, domain.Fail},
		{`avg_over_time(queue_backlog[59s]) > 100`, domain.Unknown},
		{`avg_over_time(queue_backlog[901s]) > 100`, domain.Unknown},
		{`avg_over_time(queue_backlog[7m]) >= 100`, domain.Unknown},
		{`avg_over_time(queue_backlog[7m]) > bool 100`, domain.Unknown},
		{`queue_backlog > 100`, domain.Unknown},
		{`max_over_time(queue_backlog[7m]) > 100`, domain.Unknown},
		{`queue_stalled{state="stuck"} == 1`, domain.Pass},
		{`queue_stalled > 0`, domain.Unknown},
		{`queue_stalled{state="running"} == 1`, domain.Fail},
		{`queue_error == 1 and on(pod,namespace) (time() - queue_error_time < 180)`, domain.Pass},
		{`queue_error == 1 and on(namespace) (time() - queue_error_time < 180)`, domain.Unknown},
		{`queue_error == 1`, domain.Unknown},
		{`up == 0`, domain.Fail},
	} {
		a := domain.Alert{Query: tc.query, Health: "ok", LastEvaluation: e.Now, Interval: time.Minute, Labels: map[string]string{"coverage_rule": "custom"}}
		got := e.Evaluate(t.Context(), w, r, MatchAlerts(r, []domain.Alert{a}))
		if got.Status != tc.want {
			t.Errorf("%s: want %s, got %+v", tc.query, tc.want, got)
		}
	}
}
