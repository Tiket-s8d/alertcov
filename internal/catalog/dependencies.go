package catalog

import (
	"fmt"
	"math"
	"slices"
	"time"

	"alertcov/internal/domain"
)

type dependencyDocument struct {
	On    []string `yaml:"on"`
	AnyOf []struct {
		Metric    string            `yaml:"metric"`
		Function  string            `yaml:"function"`
		Window    string            `yaml:"window"`
		Labels    map[string]string `yaml:"labels"`
		Condition struct {
			Operator string   `yaml:"operator"`
			Value    *float64 `yaml:"value"`
		} `yaml:"condition"`
	} `yaml:"any_of"`
}

func compileDependencies(docs []dependencyDocument) ([]domain.Dependency, error) {
	var deps []domain.Dependency
	for i, doc := range docs {
		d := domain.Dependency{On: doc.On}
		for j, sig := range doc.AnyOf {
			if sig.Condition.Value == nil {
				return nil, fmt.Errorf("dependencies[%d].any_of[%d] requires condition.value", i, j)
			}
			d.AnyOf = append(d.AnyOf, domain.DependencySignal{
				Metric: sig.Metric, Function: sig.Function, Window: sig.Window, Labels: sig.Labels,
				Condition: domain.Condition{Operator: sig.Condition.Operator, Value: *sig.Condition.Value},
			})
		}
		deps = append(deps, d)
	}
	return deps, nil
}

func validateDependencies(s domain.SemanticSpec) error {
	for i, d := range s.Dependencies {
		if len(d.On) == 0 || len(d.AnyOf) == 0 {
			return fmt.Errorf("dependencies[%d] requires on and any_of", i)
		}
		for j, k := range d.On {
			if !labelName.MatchString(k) || k == "__name__" || slices.Contains(d.On[:j], k) {
				return fmt.Errorf("dependencies[%d]: invalid or duplicate join key %q", i, k)
			}
		}
		for j, sig := range d.AnyOf {
			if err := validateSignal(sig); err != nil {
				return fmt.Errorf("dependencies[%d].any_of[%d]: %w", i, j, err)
			}
		}
	}
	return nil
}

func validateSignal(s domain.DependencySignal) error {
	if !metricName.MatchString(s.Metric) {
		return fmt.Errorf("invalid metric %q", s.Metric)
	}
	for key := range s.Labels {
		if !labelName.MatchString(key) || key == "__name__" {
			return fmt.Errorf("invalid label %q", key)
		}
	}
	switch s.Function {
	case "age", "raw", "binary":
		if s.Window != "" {
			return fmt.Errorf("unexpected window for %s", s.Function)
		}
	default:
		w, err := time.ParseDuration(s.Window)
		if !singleRangeFunction(s.Function) || err != nil || w < time.Second {
			return fmt.Errorf("expected age, raw, binary or a range function with a positive window")
		}
	}
	c := s.Condition
	if math.IsNaN(c.Value) || math.IsInf(c.Value, 0) {
		return fmt.Errorf("non-finite threshold")
	}
	if s.Function == "binary" && (c.Matches(0) || !c.Matches(1)) {
		return fmt.Errorf("binary condition must distinguish 1 from 0")
	}
	return validateComparison(c)
}
