package domain

import (
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
	"time"
)

// Every group must match. Any one signal in each group is sufficient.
type Dependency struct {
	On    []string           `yaml:"on" json:"on"`
	AnyOf []DependencySignal `yaml:"any_of" json:"any_of"`
}

type DependencySignal struct {
	Metric    string            `yaml:"metric" json:"metric"`
	Function  string            `yaml:"function" json:"function"`
	Window    string            `yaml:"window,omitempty" json:"window,omitempty"`
	Labels    map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Condition Condition         `yaml:"condition" json:"condition"`
}

type Phase struct {
	Name       string `yaml:"name" json:"name"`
	After      string `yaml:"after" json:"after"`
	Expect     string `yaml:"expect" json:"expect"`
	Scope      string `yaml:"scope,omitempty" json:"scope,omitempty"`
	Within     bool   `yaml:"within,omitempty" json:"within,omitempty"`
	KeepFiring bool   `yaml:"keep_firing,omitempty" json:"keep_firing,omitempty"`
}

type InputSeries struct {
	Metric     string            `yaml:"metric,omitempty" json:"metric,omitempty"`
	Labels     map[string]string `yaml:"labels,omitempty" json:"labels,omitempty"`
	Values     []string          `yaml:"values" json:"values"`
	PeerValues []string          `yaml:"peer_values,omitempty" json:"peer_values,omitempty"`
}

type Sample struct {
	Kind   string
	Number float64
	Offset time.Duration
}

// ParseSample is shared by validation and evaluation. No code is executed.
func ParseSample(token string) (Sample, error) {
	switch token {
	case "stale", "hold", "start", "now":
		return Sample{Kind: token}, nil
	}
	for _, base := range []string{"start", "now"} {
		if strings.HasPrefix(token, base+"-") || strings.HasPrefix(token, base+"+") {
			d, err := time.ParseDuration(token[len(base):])
			if err != nil {
				return Sample{}, fmt.Errorf("bad timestamp %q: %w", token, err)
			}
			return Sample{Kind: base, Offset: d}, nil
		}
	}
	n, err := strconv.ParseFloat(token, 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) {
		return Sample{}, fmt.Errorf("invalid sample %q", token)
	}
	return Sample{Kind: "number", Number: n}, nil
}

func ValidateBehavior(s SemanticSpec) error {
	b := s.Behavior
	if b == nil || len(b.Phases) == 0 || len(b.Series) == 0 {
		return fmt.Errorf("behavior needs nonempty phases and series")
	}
	names := map[string]bool{}
	var positive, negative bool
	for i, p := range b.Phases {
		if strings.TrimSpace(p.Name) == "" || names[p.Name] {
			return fmt.Errorf("phases[%d]: missing or duplicate name %q", i, p.Name)
		}
		names[p.Name] = true
		if p.After != "for" {
			d, err := time.ParseDuration(p.After)
			if err != nil || d < 0 || d > 24*time.Hour {
				return fmt.Errorf("phase %s: after must be for or a duration from 0s to 24h", p.Name)
			}
		}
		if p.Scope != "" && p.Scope != "all" && p.Scope != "target" {
			return fmt.Errorf("phase %s: invalid scope %q", p.Name, p.Scope)
		}
		switch p.Expect {
		case "firing":
			positive = true
		case "inactive":
			negative = true
		default:
			return fmt.Errorf("phase %s: expected firing or inactive", p.Name)
		}
	}
	if !positive || !negative {
		return fmt.Errorf("behavior needs both firing and inactive assertions")
	}
	inputs := map[string][]map[string]string{}
	for i, series := range b.Series {
		name := series.Metric
		if name == "" || name == "$source" {
			name = s.Metric
		}
		if !mappingMetric.MatchString(name) {
			return fmt.Errorf("series[%d]: invalid metric %q", i, name)
		}
		labels := map[string]string{}
		if name == s.Metric {
			maps.Copy(labels, s.Labels)
		}
		maps.Copy(labels, series.Labels)
		for _, existing := range inputs[name] {
			if maps.Equal(existing, labels) {
				return fmt.Errorf("series[%d]: duplicate input series %s", i, name)
			}
		}
		inputs[name] = append(inputs[name], labels)
		for key := range series.Labels {
			if !mappingLabel.MatchString(key) || key == "__name__" || key == "namespace" || key == "pod" || key == "container" {
				return fmt.Errorf("series[%d]: invalid or reserved label %q", i, key)
			}
		}
		for _, seq := range []struct {
			key    string
			values []string
		}{{"values", series.Values}, {"peer_values", series.PeerValues}} {
			if seq.key == "peer_values" && seq.values == nil {
				continue
			}
			if len(seq.values) != len(b.Phases) {
				return fmt.Errorf("series[%d].%s needs one sample per phase (%d)", i, seq.key, len(b.Phases))
			}
			for j, v := range seq.values {
				token, err := ParseSample(v)
				if err != nil {
					return fmt.Errorf("series[%d].%s at %s: %w", i, seq.key, b.Phases[j].Name, err)
				}
				if j == 0 && token.Kind == "hold" {
					return fmt.Errorf("series[%d].%s cannot start with hold", i, seq.key)
				}
			}
		}
	}
	hasInput := func(name string, required map[string]string) bool {
		for _, labels := range inputs[name] {
			matches := true
			for k, v := range required {
				if value, ok := labels[k]; !ok || value != v {
					matches = false
					break
				}
			}
			if matches {
				return true
			}
		}
		return false
	}
	if !hasInput(s.Metric, s.Labels) {
		return fmt.Errorf("missing series for source %s", s.Metric)
	}
	for _, d := range s.Dependencies {
		for _, signal := range d.AnyOf {
			if !hasInput(signal.Metric, signal.Labels) {
				return fmt.Errorf("missing series for dependency %s", signal.Metric)
			}
		}
	}
	return nil
}
