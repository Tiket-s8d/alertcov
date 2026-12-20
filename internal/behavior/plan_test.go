package behavior

import (
	"testing"
	"time"

	"alertcov/internal/domain"
)

func TestPlanPhaseTiming(t *testing.T) {
	r := Request{
		Alert:  domain.Alert{Name: "Example", Query: "signal > 0", Interval: time.Minute, For: 90 * time.Second, KeepFiringFor: 30 * time.Second},
		Labels: map[string]string{"namespace": "ns", "pod": "p"},
		Spec: domain.SemanticSpec{Metric: "signal", Behavior: &domain.BehaviorSpec{
			Phases: []domain.Phase{
				{Name: "quiet", After: "1m1s", Expect: "inactive", Scope: "all"},
				{Name: "alarm", After: "2m59s", Expect: "firing", Within: true},
				{Name: "settled", After: "for", Expect: "inactive", KeepFiring: true},
			},
			Series: []domain.InputSeries{{Values: []string{"0", "1", "0"}}},
		}},
	}
	p, err := buildPlan(r)
	if err != nil {
		t.Fatal(err)
	}
	want := []time.Duration{2 * time.Minute, 5 * time.Minute, 8 * time.Minute}
	for i, c := range p.cases {
		if c.at != want[i] {
			t.Errorf("%s: got %s want %s", c.name, c.at, want[i])
		}
	}
	r.Alert.Interval = time.Second
	r.Spec.Behavior.Phases[0].After = "24h"
	if _, err := buildPlan(r); err == nil {
		t.Fatal("accepted excessive sample count")
	}
}
