package catalog

import (
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

// Compile declarative branches to the same representation as legacy rules.
// The engine evaluates one scenario regardless of the number of alternatives.
type ruleDocument struct {
	domain.Rule `yaml:",inline"`
	Detect      *struct {
		AnyOf []branch `yaml:"any_of"`
	} `yaml:"detect"`
}

type branch struct {
	Behavior  *domain.BehaviorSpec `yaml:"behavior"`
	Metric    string               `yaml:"metric"`
	Labels    map[string]string    `yaml:"labels"`
	Healthy   map[string]string    `yaml:"healthy_labels"`
	Reasons   []string             `yaml:"reasons"`
	Functions *struct {
		AnyOf []string `yaml:"any_of"`
	} `yaml:"functions"`
	Window *struct {
		Min string `yaml:"min"`
		Max string `yaml:"max"`
	} `yaml:"window"`
	Condition struct {
		Operator string   `yaml:"operator"`
		Value    *float64 `yaml:"value"`
		Positive bool     `yaml:"detect_positive_delta"`
	} `yaml:"condition"`
	Requires *domain.TimestampRequirement `yaml:"requires"`
}

func LoadRule(path string) (domain.Rule, error) {
	var doc ruleDocument
	if err := DecodeFile(path, &doc); err != nil {
		return domain.Rule{}, err
	}
	r := doc.Rule
	if doc.Detect != nil {
		if r.Semantic != nil || len(r.Variants) != 0 || len(doc.Detect.AnyOf) == 0 {
			return r, fmt.Errorf("%s: provide a nonempty detect.any_of separately from legacy semantic rules", path)
		}
		for i, b := range doc.Detect.AnyOf {
			specs, err := b.compile()
			if err != nil {
				return r, fmt.Errorf("%s: detect.any_of[%d]: %w", path, i, err)
			}
			for _, s := range specs {
				if r.Semantic == nil {
					r.Semantic = &s
				} else {
					r.Variants = append(r.Variants, s)
				}
			}
		}
	}
	id := strings.TrimSuffix(filepath.Base(path), ".yaml")
	if err := validate(id, r); err != nil {
		return r, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

func validateComparison(c domain.Condition) error {
	if !metricsql.IsBinaryOpCmp(c.Operator) {
		return fmt.Errorf("expected a comparison, got %q", c.Operator)
	}
	return nil
}

var metricName = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
var labelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func (b branch) compile() ([]domain.SemanticSpec, error) {
	if v := b.Behavior; v != nil {
		if v.Within != "" {
			if d, err := time.ParseDuration(v.Within); err != nil || d < time.Second || d > 24*time.Hour {
				return nil, fmt.Errorf("behavior.within must be between 1s and 24h")
			}
		}
		d, err := time.ParseDuration(v.Recovery)
		if err != nil || d < time.Second || d > 24*time.Hour {
			return nil, fmt.Errorf("behavior.recovery must be between 1s and 24h")
		}
		if math.IsNaN(v.Healthy) || math.IsNaN(v.Failure) || math.IsInf(v.Healthy, 0) || math.IsInf(v.Failure, 0) {
			return nil, fmt.Errorf("behavior values must be finite")
		}
		switch v.Kind {
		case "binary":
			if (v.Healthy != 0 && v.Healthy != 1) || (v.Failure != 0 && v.Failure != 1) {
				return nil, fmt.Errorf("binary behavior expects 0 or 1")
			}
		case "counter":
			if v.Healthy < 0 || v.Failure <= 0 {
				return nil, fmt.Errorf("counter behavior needs nonnegative baseline and positive increment")
			}
		case "age":
			if v.Healthy < 0 || v.Failure <= v.Healthy {
				return nil, fmt.Errorf("age behavior expects increasing nonnegative ages in seconds")
			}
		case "gauge":
		default:
			return nil, fmt.Errorf("unsupported behavior.kind %q", v.Kind)
		}
		if v.Kind != "counter" && v.Healthy == v.Failure && b.Requires == nil {
			return nil, fmt.Errorf("behavior healthy and failure samples must differ")
		}
	}
	// An omitted healthy state must not activate defaults for legacy metrics.
	if b.Healthy == nil {
		b.Healthy = map[string]string{}
	}
	functions := []string{"binary"}
	if b.Functions != nil {
		functions = b.Functions.AnyOf
		if len(functions) == 0 {
			return nil, fmt.Errorf("functions.any_of is empty")
		}
	}
	if b.Window != nil {
		minimum, e1 := time.ParseDuration(b.Window.Min)
		maximum, e2 := time.ParseDuration(b.Window.Max)
		if e1 != nil || e2 != nil || minimum < time.Second || maximum < minimum {
			return nil, fmt.Errorf("window requires 1s <= min <= max")
		}
	}
	for key, value := range b.Healthy {
		if failed, ok := b.Labels[key]; !ok || value == failed {
			return nil, fmt.Errorf("healthy_labels.%s needs a different failure label value", key)
		}
	}
	if b.Requires != nil {
		req := b.Requires
		if name := req.AlternativeCounter; name != "" && (!metricName.MatchString(name) || name == req.Metric || name == b.Metric) {
			return nil, fmt.Errorf("requires.alternative_counter needs a distinct metric name")
		}
		age, err := time.ParseDuration(req.MaxAge)
		if !metricName.MatchString(req.Metric) || age < time.Second || err != nil || len(req.On) == 0 {
			return nil, fmt.Errorf("requires needs metric, max_age >= 1s and nonempty on")
		}
		for i, key := range req.On {
			if !labelName.MatchString(key) || key == "__name__" || slices.Contains(req.On[:i], key) {
				return nil, fmt.Errorf("invalid or duplicate requires.on key %q", key)
			}
		}
	}
	var specs []domain.SemanticSpec
	for i, fn := range functions {
		if slices.Contains(functions[:i], fn) {
			return nil, fmt.Errorf("duplicate function %q", fn)
		}
		s := domain.SemanticSpec{Mode: fn, Metric: b.Metric, Labels: b.Labels, HealthyLabels: b.Healthy, Alternatives: b.Reasons, Requires: b.Requires}
		s.Behavior = b.Behavior
		if b.Behavior != nil && b.Functions == nil && b.Window == nil && b.Condition.Operator == "" && b.Condition.Value == nil && !b.Condition.Positive {
			s.Mode = "behavior"
			return []domain.SemanticSpec{s}, nil
		}
		switch fn {
		case "raw", "age", "binary":
			if b.Window != nil {
				return nil, fmt.Errorf("unexpected window for %s", fn)
			}
		default:
			if !singleRangeFunction(fn) || b.Window == nil {
				return nil, fmt.Errorf("expected a range function and window for %q", fn)
			}
			s.MinWindow, s.Window = b.Window.Min, b.Window.Max
		}
		if b.Condition.Positive {
			if b.Condition.Value != nil || b.Condition.Operator != "" || (fn != "increase" && fn != "rate") {
				return nil, fmt.Errorf("detect_positive_delta requires increase or rate without an explicit comparison")
			}
			s.Condition = domain.Condition{Operator: ">", Value: 0}
			specs = append(specs, s)
			if fn == "increase" {
				s.Condition = domain.Condition{Operator: ">=", Value: 1}
				specs = append(specs, s)
			}
			continue
		}
		if b.Condition.Value == nil || b.Condition.Operator == "" {
			return nil, fmt.Errorf("condition needs operator and value")
		}
		s.Condition = domain.Condition{Operator: b.Condition.Operator, Value: *b.Condition.Value}
		specs = append(specs, s)
	}
	return specs, nil
}

// The matcher expects one range selector and its original series labels.
// Functions taking parameters, generating new series or checking absence
// cannot be analyzed with that contract.
func singleRangeFunction(fn string) bool {
	if strings.ToLower(fn) != fn || metricsql.GetRollupArgIdx(&metricsql.FuncExpr{Name: fn}) != 0 {
		return false
	}
	switch fn {
	case "absent_over_time", "histogram_over_time", "duration_over_time", "predict_linear", "holt_winters",
		"count_eq_over_time", "count_gt_over_time", "count_le_over_time", "count_ne_over_time",
		"share_eq_over_time", "share_gt_over_time", "share_le_over_time",
		"sum_eq_over_time", "sum_gt_over_time", "sum_le_over_time", "rollup":
		return false
	}
	return !strings.HasPrefix(fn, "rollup_")
}
