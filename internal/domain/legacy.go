package domain

import (
	_ "embed"
	"fmt"
	"time"

	"gopkg.in/yaml.v3"
)

//go:embed legacy.yaml
var legacyData []byte

type LabelMetric struct {
	Source string
	Plain  bool
	UID    bool
	Batch  bool
}

func LabelMetricFor(metric string) LabelMetric {
	return legacy.LabelMetrics[metric]
}

var legacy struct {
	LabelMetrics map[string]LabelMetric `yaml:"label_metrics"`
	Counter      []DependencySignal
	Rules        map[string]SemanticSpec
	Healthy      map[string]map[string]string
	Modes        map[string]struct {
		Mode      string
		Labels    map[string]string
		Timestamp string
		On        []string
	}
}

func init() {
	if err := yaml.Unmarshal(legacyData, &legacy); err != nil {
		panic(err)
	}
}

// NormalizeLegacy converts older YAML shorthand once, before matching.
// Clearing Requires prevents recursive joins from reintroducing a dependency.
func NormalizeLegacy(s SemanticSpec) (SemanticSpec, error) {
	if preset, ok := legacy.Modes[s.Mode]; ok {
		for k, v := range preset.Labels {
			if s.Labels[k] != v {
				return s, fmt.Errorf("%s requires %s=%s", s.Mode, k, v)
			}
		}
		if preset.Timestamp != "" {
			s.Requires = &TimestampRequirement{Metric: preset.Timestamp, MaxAge: s.Window, On: preset.On}
			s.Window = ""
		}
		s.Mode = preset.Mode
	}
	if s.HealthyLabels == nil && (s.Mode == "" || s.Mode == "binary") {
		s.HealthyLabels = legacy.Healthy[s.Metric]
	}
	if req := s.Requires; req != nil {
		if len(s.Dependencies) > 0 {
			return s, fmt.Errorf("cannot mix requires with dependencies")
		}
		age, err := time.ParseDuration(req.MaxAge)
		if err != nil || age < time.Second {
			return s, fmt.Errorf("invalid requires.max_age %q", req.MaxAge)
		}
		d := Dependency{On: req.On, AnyOf: []DependencySignal{{Metric: req.Metric, Function: "age", Condition: Condition{Operator: "<", Value: age.Seconds()}}}}
		if req.AlternativeCounter != "" {
			for _, signal := range legacy.Counter {
				signal.Metric, signal.Window = req.AlternativeCounter, req.MaxAge
				d.AnyOf = append(d.AnyOf, signal)
			}
		}
		s.Dependencies = []Dependency{d}
		s.Requires = nil
	}
	return s, nil
}
