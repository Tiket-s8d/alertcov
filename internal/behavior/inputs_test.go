package behavior

import (
	"math"
	"strings"
	"testing"
	"time"

	"alertcov/internal/domain"
)

func TestInputs(t *testing.T) {
	for _, tc := range []struct{ kind, want string }{
		{"binary", "0 0 1 1 0 0"},
		{"gauge", "0 0 1 1 0 0"},
		{"counter", "2 2 3 3 3 3"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			s := domain.SemanticSpec{Metric: "example", Labels: map[string]string{"reason": "bad"}, Behavior: &domain.BehaviorSpec{Kind: tc.kind, Healthy: 0, Failure: 1}}
			if tc.kind == "counter" {
				s.Behavior.Healthy = 2
			}
			got, err := Inputs(s, map[string]string{"pod": "a\"b"}, 100, time.Second, 2, 2, 1)
			if err != nil || len(got) != 1 || got[0].Values != tc.want || got[0].Series != `example{pod="a\"b",reason="bad"}` {
				t.Fatalf("%+v %v", got, err)
			}
		})
	}
}

func TestHealthyAndTimestamp(t *testing.T) {
	s := domain.SemanticSpec{Metric: "example", Labels: map[string]string{"phase": "Failed"}, HealthyLabels: map[string]string{"phase": "Running"}, Behavior: &domain.BehaviorSpec{Kind: "binary", Failure: 1}, Requires: &domain.TimestampRequirement{Metric: "timestamp", MaxAge: "15m", On: []string{"pod"}}}
	got, err := Inputs(s, map[string]string{"pod": "p"}, 1000, time.Second, 2, 2, 1)
	if err != nil || len(got) != 3 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[1].Values != "1 1 0 0 1 1" || got[2].Values != "99 99 1002 1002 1002 1002" || got[2].Series != `timestamp{pod="p"}` {
		t.Fatalf("%+v", got)
	}
}

func TestAgeAndValidation(t *testing.T) {
	s := domain.SemanticSpec{Metric: "example", Behavior: &domain.BehaviorSpec{Kind: "age", Healthy: 899, Failure: 901}}
	got, err := Inputs(s, nil, 2000, time.Second, 2, 2, 1)
	if err != nil || got[0].Values != "1101 1102 1101 1101 stale stale" {
		t.Fatalf("%+v %v", got, err)
	}
	if _, err = ConstantSeries("bad-name", nil, 1, 1); err == nil {
		t.Fatal("accepted invalid metric")
	}
	if _, err = ConstantSeries("ok", nil, math.NaN(), 1); err == nil {
		t.Fatal("accepted NaN")
	}
	if _, err = Inputs(s, nil, 0, 0, 1, 1, 1); err == nil {
		t.Fatal("accepted zero step")
	}
	c, err := ConstantSeries("ok", map[string]string{"z": "x", "a": "b"}, 2, 3)
	if err != nil || !strings.Contains(c.Series, `a="b",z="x"`) || c.Values != "2 2 2" {
		t.Fatalf("%+v %v", c, err)
	}
}
