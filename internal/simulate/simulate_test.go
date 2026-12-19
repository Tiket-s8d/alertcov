package simulate

import "testing"

func TestRun(t *testing.T) {
	oom := Series{Metric: "container_oom_events_total", Labels: map[string]string{"instance": "a"}, Values: []float64{0, 0, 0, 0, 0, 0}}
	bad := oom
	bad.Values = []float64{0, 0, 0, 0, 0, 1}
	node := Series{Metric: "node_labels", Labels: map[string]string{"instance": "a", "owner": "team"}, Values: []float64{1, 1, 1, 1, 1, 1}}
	c := Case{Expr: `increase(container_oom_events_total[5m]) > 0 and on(instance) node_labels{owner="team"}`, Step: "1m", Healthy: []Series{oom, node}, Failure: []Series{bad, node}}
	got, err := Run(c)
	if err != nil || got.HealthyFires || !got.FailureFires {
		t.Fatalf("%+v %v", got, err)
	}
	node.Labels = map[string]string{"instance": "b", "owner": "team"}
	c.Failure = []Series{bad, node}
	got, err = Run(c)
	if err != nil || got.FailureFires {
		t.Fatalf("join mismatch: %+v %v", got, err)
	}
	c.Failure = []Series{bad}
	got, err = Run(c)
	if err != nil || got.FailureFires {
		t.Fatalf("missing gate: %+v %v", got, err)
	}
}

func TestExpressions(t *testing.T) {
	series := []Series{
		{Metric: "x", Labels: map[string]string{"job": "a", "instance": "1"}, Values: []float64{2, 4, 1}},
		{Metric: "x", Labels: map[string]string{"job": "a", "instance": "2"}, Values: []float64{0, 0, 2}},
		{Metric: "x", Labels: map[string]string{"job": "b", "instance": "3"}, Values: []float64{0, 0, 0}},
	}
	for _, tc := range []struct {
		expr string
		fire bool
	}{
		{`sum by(job) (increase(x{job=~"a|b"}[2m])) > 4`, true},
		{`max by(job) (increase(x[2m])) > 4`, false},
		{`rate(x{instance="1"}[2m]) > 0.02`, true},
		{`max_over_time(x{instance="1"}[2m]) == 4`, true},
		{`min_over_time(x{instance="2"}[1m]) == 2`, true},
		{`avg_over_time(x{instance="1"}[2m]) == 2.5`, true},
		{`sum_over_time(x{instance="1"}[2m]) == 5`, true},
		{`3 < x{job="a"}`, false},
		{`x{job!="a",instance!~"2|3"} > 0`, false},
		{`(x{job="a"} * 2) > 3`, true},
		{`missing > 0`, false},
	} {
		t.Run(tc.expr, func(t *testing.T) {
			r, err := Run(Case{Expr: tc.expr, Step: "1m", Healthy: series, Failure: series})
			if err != nil || r.HealthyFires != tc.fire || r.FailureFires != tc.fire {
				t.Fatalf("%+v %v", r, err)
			}
		})
	}
}
func TestReject(t *testing.T) {
	s := Series{Metric: "x", Values: []float64{1, 2}}
	for _, c := range []Case{
		{Expr: "x > 0", Step: "bad"},
		{Expr: "increase(x[5m]) > 0", Step: "1m", Healthy: []Series{s}},
		{Expr: "increase(x[90s]) > 0", Step: "1m", Healthy: []Series{s}},
		{Expr: "x > bool 0", Step: "1m", Healthy: []Series{s}},
		{Expr: "abs(x) > 0", Step: "1m", Healthy: []Series{s}},
		{Expr: "x + x", Step: "1m", Healthy: []Series{s}},
		{Expr: "time() - x > 0", Step: "1m", Healthy: []Series{s}},
		{Expr: "x > 0", Step: "1m", Failure: []Series{s}},
		{Expr: "x > 0", Step: "1m", Healthy: []Series{s, s}},
		{Expr: "x > 0", Step: "1m", Healthy: []Series{s, {Metric: "y", Values: []float64{1}}}},
	} {
		if len(c.Failure) == 0 {
			c.Failure = []Series{s}
		}
		if _, err := Run(c); err == nil {
			t.Errorf("expected error for %+v", c)
		}
	}
}

func TestAge(t *testing.T) {
	at := int64(2000)
	got, err := Run(Case{Expr: "time() - last_update > 900", Step: "1m", At: &at,
		Healthy: []Series{{Metric: "last_update", Values: []float64{1100}}},
		Failure: []Series{{Metric: "last_update", Values: []float64{1099}}},
	})
	if err != nil || got.HealthyFires || !got.FailureFires {
		t.Fatalf("%+v %v", got, err)
	}
}
