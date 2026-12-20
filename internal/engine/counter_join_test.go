package engine

import (
	"strings"
	"testing"
	"time"

	"alertcov/internal/catalog"
	"alertcov/internal/domain"
)

func TestCounterJoin(t *testing.T) {
	r, err := catalog.LoadRule("../../rules/kubernetes.oomkilled.yaml")
	if err != nil {
		t.Fatal(err)
	}
	e := Engine{Now: time.Now()}
	w := domain.Workload{Namespace: "example-test", Replicas: 1, Containers: []domain.Container{{Pod: "api-1", Name: "app"}}}
	const left = `sum by(namespace,pod,container)(increase(kube_pod_container_status_restarts_total{namespace=~"example-.*"}[15m])) > 0`
	const right = `(max by(namespace,pod,container)(kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}) == 1)`
	const join = " and on(namespace,pod,container) "
	for _, tc := range []struct {
		expr string
		want domain.Status
	}{
		{left + join + right, domain.Pass},
		{right + join + "(" + left + ")", domain.Pass},
		{strings.Replace(left, "example-.*", "example.", 1) + join + right, domain.Fail},
		{strings.Replace(left, "[15m]", "[1h]", 1) + join + right, domain.Unknown},
		{left + " and on(pod) " + right, domain.Unknown},
		{left + join + strings.Replace(right, "pod,container", "pod", 1), domain.Unknown},
		{left + join + strings.Replace(right, "OOMKilled", "Error", 1), domain.Fail},
	} {
		a := domain.Alert{Query: tc.expr, Health: "ok", Interval: time.Minute, LastEvaluation: e.Now}
		got := e.Evaluate(t.Context(), w, r, MatchAlerts(r, []domain.Alert{a}))
		if got.Status != tc.want {
			t.Errorf("%s want %s got %+v", tc.expr, tc.want, got)
		}
	}
}
