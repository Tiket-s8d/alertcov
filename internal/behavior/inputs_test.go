package behavior

import (
	"math"
	"strings"
	"testing"
	"time"

	"alertcov/internal/domain"
)

func TestTimelineSeries(t *testing.T) {
	s := domain.SemanticSpec{Metric: "example", Labels: map[string]string{"reason": "bad"}, Behavior: &domain.BehaviorSpec{
		Phases: []domain.Phase{{Name: "arbitrary"}, {Name: "another"}, {Name: "last"}},
		Series: []domain.InputSeries{
			{Values: []string{"2", "now-5s", "hold"}, PeerValues: []string{"stale", "start-2s", "3"}},
			{Metric: "other", Labels: map[string]string{"extra": "yes"}, Values: []string{"start", "now", "stale"}},
		},
	}}
	spans := []phaseSpan{{start: 0}, {start: 2 * time.Second}, {start: 4 * time.Second}}
	labels := map[string]string{"pod": "a\"b", "reason": "bad"}
	got, err := timelineSeries(s, labels, 100, time.Second, spans, 6, false)
	if err != nil || len(got) != 2 {
		t.Fatalf("%+v %v", got, err)
	}
	if got[0].Series != `example{pod="a\"b",reason="bad"}` || got[0].Values != "2 2 97 98 98 98" {
		t.Fatalf("%+v", got[0])
	}
	if got[1].Series != `other{extra="yes",pod="a\"b"}` || got[1].Values != "100 100 102 103 stale stale" {
		t.Fatalf("%+v", got[1])
	}
	peer, err := timelineSeries(s, labels, 100, time.Second, spans, 6, true)
	if err != nil || len(peer) != 1 || peer[0].Values != "stale stale 100 100 3 3" || !strings.Contains(peer[0].Series, "-neighbor") {
		t.Fatalf("%+v %v", peer, err)
	}
}

func TestConstantSeries(t *testing.T) {
	if _, err := ConstantSeries("bad-name", nil, 1, 1); err == nil {
		t.Fatal("accepted invalid metric")
	}
	if _, err := ConstantSeries("ok", nil, math.NaN(), 1); err == nil {
		t.Fatal("accepted NaN")
	}
	if _, err := ConstantSeries("ok", nil, 1, 0); err == nil {
		t.Fatal("accepted empty series")
	}
	c, err := ConstantSeries("ok", map[string]string{"z": "x", "a": "b"}, 2, 3)
	if err != nil || c.Series != `ok{a="b",z="x"}` || c.Values != "2 2 2" {
		t.Fatalf("%+v %v", c, err)
	}
}
