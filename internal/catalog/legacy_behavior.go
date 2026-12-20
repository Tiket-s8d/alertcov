package catalog

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"math"
	"text/template"
	"time"

	"alertcov/internal/domain"
	"gopkg.in/yaml.v3"
)

type behaviorDocument struct {
	domain.BehaviorSpec `yaml:",inline"`
	Kind                string   `yaml:"kind"`
	Within              string   `yaml:"within"`
	Recovery            string   `yaml:"recovery"`
	Healthy             *float64 `yaml:"healthy"`
	Failure             *float64 `yaml:"failure"`
}

//go:embed legacy_behavior.yaml.tmpl
var legacyText string

// Only the bundled migration template is executable. Data in rule files
// is never interpreted as a template.
var legacyBehavior = template.Must(template.New("legacy").Funcs(template.FuncMap{
	"integer": func(v float64) bool { return v == math.Trunc(v) },
	"older": func(raw string) string {
		d, _ := time.ParseDuration(raw) // requires.max_age was validated before rendering
		return (d + time.Second).String()
	},
	"add":    func(a, b float64) float64 { return a + b },
	"labels": func(v map[string]string) string { data, _ := json.Marshal(v); return string(data) },
}).Parse(legacyText))

func (v *behaviorDocument) compile(b branch) (*domain.BehaviorSpec, error) {
	if v.Phases != nil || v.Series != nil {
		if v.Kind != "" || v.Within != "" || v.Recovery != "" || v.Healthy != nil || v.Failure != nil {
			return nil, fmt.Errorf("cannot mix explicit phases/series and legacy behavior fields")
		}
		return &v.BehaviorSpec, nil
	}
	var h, f float64
	if v.Healthy != nil {
		h = *v.Healthy
	}
	if v.Failure != nil {
		f = *v.Failure
	}
	if math.IsNaN(h) || math.IsNaN(f) || math.IsInf(h, 0) || math.IsInf(f, 0) {
		return nil, fmt.Errorf("behavior values must be finite")
	}
	switch v.Kind {
	case "counter":
		if h < 0 || f <= 0 {
			return nil, fmt.Errorf("invalid counter baseline or increment")
		}
	case "age":
		if h < 0 || f <= h {
			return nil, fmt.Errorf("invalid ages")
		}
	case "binary":
		if h != 0 && h != 1 || f != 0 && f != 1 {
			return nil, fmt.Errorf("expected binary values")
		}
	case "gauge":
	default:
		return nil, fmt.Errorf("unknown legacy behavior kind %q", v.Kind)
	}
	if v.Kind != "counter" && h == f && b.Requires == nil {
		return nil, fmt.Errorf("identical healthy and failure samples")
	}
	for _, raw := range []string{v.Recovery, v.Within} {
		if raw == "" && v.Recovery != "" {
			continue
		}
		d, err := time.ParseDuration(raw)
		if err != nil || d < time.Second || d > 24*time.Hour {
			return nil, fmt.Errorf("invalid behavior duration %q", raw)
		}
	}
	var buf bytes.Buffer
	data := struct {
		Kind, Within, Recovery string
		Healthy, Failure       float64
		Requires               *domain.TimestampRequirement
		Inverse                map[string]string
	}{v.Kind, v.Within, v.Recovery, h, f, b.Requires, b.Healthy}
	if err := legacyBehavior.Execute(&buf, data); err != nil {
		return nil, err
	}
	var spec domain.BehaviorSpec
	if err := yaml.Unmarshal(buf.Bytes(), &spec); err != nil {
		return nil, err
	}
	return &spec, nil
}
