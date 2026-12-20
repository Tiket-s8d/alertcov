package behavior

import (
	"errors"
	"os"
	"testing"
	"time"

	"alertcov/internal/catalog"
	"alertcov/internal/domain"
)

func TestVerdict(t *testing.T) {
	p := plan{cases: []checkpoint{{"healthy", "inactive", time.Minute}, {"failure", "firing", time.Minute * 2}}}
	for _, tc := range []struct {
		log  string
		err  error
		want domain.Status
	}{
		{"SUCCESS\n", nil, domain.Pass},
		{"", nil, domain.Unknown},
		{"FAILED\ninvalid query", errors.New("exit 1"), domain.Unknown},
		{"FAILED\nexpr: blah, time: 1m0s,\n exp: nil\n got: {} 1E+00", errors.New("exit 1"), domain.Fail},
	} {
		got := p.verdict(tc.log, tc.err)
		if got[0].Status != tc.want {
			t.Errorf("%v: %+v", tc, got)
		}
	}
}

func TestRealTool(t *testing.T) {
	path := os.Getenv("VMALERT_TOOL")
	if path == "" {
		t.Skip("set VMALERT_TOOL to test real vmalert-tool")
	}
	tool, err := NewTool(path)
	if err != nil {
		t.Fatal(err)
	}
	r, err := catalog.LoadRule("../../rules/kubernetes.oomkilled.yaml")
	if err != nil {
		t.Fatal(err)
	}
	req := Request{Labels: map[string]string{"namespace": "prod", "pod": "worker-1", "container": "app", "instance": "i"}, Alert: domain.Alert{Name: "Test", Interval: time.Minute}}
	t.Run("firing deadline", func(t *testing.T) {
		q, err := catalog.LoadRule("../../examples/queue-depth.yaml")
		if err != nil {
			t.Fatal(err)
		}
		tc := req
		tc.Spec = q.SemanticDefinition()
		tc.Alert.Query = "avg_over_time(app_queue_depth[2m]) > 100"
		for _, d := range []time.Duration{2 * time.Minute, 6 * time.Minute} {
			tc.Alert.For = d
			checks := tool.Run(t.Context(), tc)
			if len(checks) != 4 || (checks[1].Status == domain.Pass) != (d <= 5*time.Minute) {
				t.Errorf("for=%s: %+v", d, checks)
			}
		}
	})
	t.Run("restart threshold", func(t *testing.T) {
		q, err := catalog.LoadRule("../../rules/kubernetes.frequent_restarts.yaml")
		if err != nil {
			t.Fatal(err)
		}
		tc := req
		tc.Spec = q.SemanticDefinition()
		tc.Alert.Query = "increase(kube_pod_container_status_restarts_total[15m]) > 0"
		checks := tool.Run(t.Context(), tc)
		if len(checks) != 5 || checks[4].Status != domain.Fail {
			t.Errorf("expected below-threshold failure: %+v", checks)
		}
	})
	for _, tc := range []struct {
		expr string
		idx  int
		want domain.Status
	}{
		{`rate(container_oom_events_total[5m]) * 60 > 0 and on(instance) node_labels{owner="team"}`, 1, domain.Pass},
		{`increase(container_oom_events_total[5m]) > 1`, 1, domain.Fail},
		{`container_oom_events_total > 0`, 1, domain.Fail},
		{`sum by(namespace,pod,container)(increase(kube_pod_container_status_restarts_total[15m])) > 0 and on(namespace,pod,container) (max by(namespace,pod,container)(kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}) == 1)`, 0, domain.Pass},
		{`increase(kube_pod_container_status_restarts_total[15m]) > 0 and on(namespace,pod,container) (kube_pod_container_status_last_terminated_reason > 0)`, 0, domain.Fail},
		{`kube_pod_container_status_last_terminated_reason{reason="OOMKilled"} > 0 and on(namespace,pod,container) (time() - kube_pod_container_status_last_terminated_timestamp < 900)`, 0, domain.Pass},
		{`kube_pod_container_status_last_terminated_reason{reason="OOMKilled"} > 0`, 0, domain.Fail},
	} {
		req.Gates = map[string]map[string]string{"node_labels": {"owner": "team", "instance": "i"}}
		req.Alert.Query = tc.expr
		req.Spec = r.SemanticDefinitions()[tc.idx]
		got := tool.Run(t.Context(), req)
		status := domain.Pass
		for _, c := range got {
			if c.Status != domain.Pass {
				status = c.Status
			}
		}
		if status != tc.want {
			t.Errorf("%s: want %s, got %+v", tc.expr, tc.want, got)
		}
	}
}
