package behavior

import (
	"errors"
	"reflect"
	"strings"
	"testing"

	"alertcov/internal/domain"
)

func TestDiscover(t *testing.T) {
	spec := domain.SemanticSpec{Metric: "raw", Behavior: &domain.BehaviorSpec{Series: []domain.InputSeries{{Metric: "stamp"}}}}
	recordings := []domain.Alert{
		{Name: "first", Query: `sum(rate(raw{zone="a"}[5m]))`},
		{Name: "second", Query: `first * 3`},
	}
	result, err := Discover(domain.Alert{Name: "alert", Query: `second and on (pod) (gate{kind="a"} == 1)`}, recordings, spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Recordings) != 2 || result.Recordings[0].Name != "first" || result.Recordings[1].Name != "second" {
		t.Fatalf("recording order: %+v", result.Recordings)
	}
	if !reflect.DeepEqual(result.Gates, []string{"gate"}) || len(result.Sources) != 1 {
		t.Fatalf("discovery: %+v", result)
	}
	if got := string(result.Sources[0].AppendString(nil)); !strings.Contains(got, `zone="a"`) {
		t.Fatalf("source filters lost: %s", got)
	}
	if recordings[0].Query != `sum(rate(raw{zone="a"}[5m]))` {
		t.Fatal("recording mutated")
	}
	for _, q := range []string{`abs(raw{zone=~"a|b"}) + raw{zone="c"}`, `raw and on (pod) stamp`, `raw and on (pod) gate`} {
		if _, err := Discover(domain.Alert{Query: q}, nil, spec); err != nil {
			t.Errorf("%s: %v", q, err)
		}
	}
}

func TestDiscoverRequiresEachGroupAcrossRecordings(t *testing.T) {
	spec := domain.SemanticSpec{Metric: "input", Dependencies: []domain.Dependency{
		{AnyOf: []domain.DependencySignal{{Metric: "x"}, {Metric: "y"}}},
		{AnyOf: []domain.DependencySignal{{Metric: "z"}}},
	}}
	records := []domain.Alert{{Name: "computed", Query: "input + y"}}
	if _, err := Discover(domain.Alert{Query: "computed + z"}, records, spec); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"computed", "input + z"} {
		if _, err := Discover(domain.Alert{Query: q}, records, spec); !errors.Is(err, ErrMissingDependency) {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

func TestDiscoverErrors(t *testing.T) {
	spec := domain.SemanticSpec{Metric: "raw"}
	tests := []struct {
		query   string
		records []domain.Alert
		want    string
	}{
		{query: "other", want: "candidate"},
		{query: "raw + other", want: "unresolved"},
		{query: "raw and on (pod) (other > 1)", want: "unresolved"},
		{query: "raw + rec", records: []domain.Alert{{Name: "rec", Query: "raw"}, {Name: "rec", Query: "raw"}}, want: "ambiguous"},
		{query: "rec", records: []domain.Alert{{Name: "rec", Query: "raw + rec"}}, want: "cycle"},
		{query: "rec", records: []domain.Alert{{Name: "rec", Query: "raw", DatasourceType: "graphite"}}, want: "datasource"},
		{query: `{__name__=~"raw.*"}`, want: "exact"},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			_, err := Discover(domain.Alert{Query: tt.query}, tt.records, spec)
			if tt.want == "candidate" {
				if !errors.Is(err, ErrNotCandidate) {
					t.Fatalf("expected sentinel, got %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("expected %s, got %v", tt.want, err)
			}
		})
	}
}
