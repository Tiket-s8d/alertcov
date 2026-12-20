package behavior

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"alertcov/internal/domain"
)

type Series struct {
	Series string `yaml:"series"`
	Values string `yaml:"values"`
}

var metricPattern = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
var labelPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func seriesName(metric string, labels map[string]string) (string, error) {
	if !metricPattern.MatchString(metric) {
		return "", fmt.Errorf("invalid metric %q", metric)
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		if !labelPattern.MatchString(k) || k == "__name__" {
			return "", fmt.Errorf("invalid label %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(keys))
	for _, k := range keys {
		pairs = append(pairs, k+"="+strconv.Quote(labels[k]))
	}
	return metric + "{" + strings.Join(pairs, ",") + "}", nil
}

func number(v float64) (string, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return "", fmt.Errorf("nonfinite value")
	}
	return strconv.FormatFloat(v, 'g', -1, 64), nil
}

func ConstantSeries(metric string, labels map[string]string, value float64, count int) (Series, error) {
	if count < 1 {
		return Series{}, fmt.Errorf("count must be positive")
	}
	name, err := seriesName(metric, labels)
	if err != nil {
		return Series{}, err
	}
	val, err := number(value)
	if err != nil {
		return Series{}, err
	}
	values := make([]string, count)
	for i := range values {
		values[i] = val
	}
	return Series{name, strings.Join(values, " ")}, nil
}

// Inputs creates a single timeline with an inclusive final recovery sample.
func Inputs(s domain.SemanticSpec, labels map[string]string, startUnix int64, step time.Duration, healthySteps, failureSteps, recoverySteps int) ([]Series, error) {
	if step < time.Second || step%time.Second != 0 || healthySteps < 1 || failureSteps < 1 || recoverySteps < 0 {
		return nil, fmt.Errorf("invalid timeline")
	}
	if s.Behavior == nil {
		return nil, fmt.Errorf("missing behavior for %s", s.Metric)
	}
	b := s.Behavior
	target := make(map[string]string, len(labels)+len(s.Labels))
	for k, v := range labels {
		target[k] = v
	}
	for k, v := range s.Labels {
		target[k] = v
	}
	if len(s.Alternatives) > 0 {
		found := false
		for _, reason := range s.Alternatives {
			if target["reason"] == reason {
				found = true
				break
			}
		}
		if !found {
			target["reason"] = s.Alternatives[0]
		}
	}
	count := healthySteps + failureSteps + recoverySteps + 1
	name, err := seriesName(s.Metric, target)
	if err != nil {
		return nil, err
	}
	vals := make([]string, count)
	healthy, err := number(b.Healthy)
	if err != nil {
		return nil, err
	}
	failure, err := number(b.Failure)
	if err != nil {
		return nil, err
	}
	seconds := int64(step / time.Second)
	switch b.Kind {
	case "binary", "gauge":
		for i := range vals {
			vals[i] = healthy
			if i >= healthySteps && i < healthySteps+failureSteps {
				vals[i] = failure
			}
		}
	case "counter":
		jump, err := number(b.Healthy + b.Failure)
		if err != nil {
			return nil, err
		}
		for i := range vals {
			vals[i] = healthy
			if i >= healthySteps {
				vals[i] = jump
			}
		}
	case "age":
		if b.Healthy < 0 || b.Failure <= b.Healthy {
			return nil, fmt.Errorf("age behavior requires increasing nonnegative ages")
		}
		stamp := strconv.FormatFloat(float64(startUnix+int64(healthySteps)*seconds)-b.Failure, 'f', -1, 64)
		for i := range vals {
			vals[i] = "stale"
			if i < healthySteps {
				vals[i] = strconv.FormatFloat(float64(startUnix+int64(i)*seconds)-b.Healthy, 'f', -1, 64)
			} else if i < healthySteps+failureSteps {
				vals[i] = stamp
			}
		}
	default:
		return nil, fmt.Errorf("unsupported behavior %q", b.Kind)
	}
	result := []Series{{name, strings.Join(vals, " ")}}
	// Emit the complementary healthy label series for one-hot metrics.
	if len(s.HealthyLabels) > 0 {
		other := make(map[string]string, len(target))
		for k, v := range target {
			other[k] = v
		}
		for k, v := range s.HealthyLabels {
			other[k] = v
		}
		n, err := seriesName(s.Metric, other)
		if err != nil {
			return nil, err
		}
		v := make([]string, count)
		for i := range v {
			v[i] = "0"
			if b.Kind == "binary" && vals[i] == "0" || b.Kind != "binary" && (i < healthySteps || i >= healthySteps+failureSteps) {
				v[i] = "1"
			}
		}
		result = append(result, Series{n, strings.Join(v, " ")})
	}
	if req := s.Requires; req != nil {
		joinLabels := make(map[string]string, len(labels))
		for k, v := range labels {
			joinLabels[k] = v
		}
		for k := range s.Labels {
			delete(joinLabels, k)
		}
		for _, k := range req.On {
			if v, ok := target[k]; ok {
				joinLabels[k] = v
			}
		}
		n, err := seriesName(req.Metric, joinLabels)
		if err != nil {
			return nil, err
		}
		age, err := time.ParseDuration(req.MaxAge)
		if err != nil || age < time.Second {
			return nil, fmt.Errorf("invalid max age")
		}
		v := make([]string, count)
		fresh := startUnix + int64(healthySteps)*seconds
		old := startUnix - int64(age/time.Second) - seconds
		for i := range v {
			switch {
			case i < healthySteps:
				v[i] = strconv.FormatInt(old, 10)
			default:
				v[i] = strconv.FormatInt(fresh, 10)
			}
		}
		result = append(result, Series{n, strings.Join(v, " ")})
		if req.AlternativeCounter != "" {
			counterName, err := seriesName(req.AlternativeCounter, joinLabels)
			if err != nil {
				return nil, err
			}
			for i := range v {
				v[i] = "2"
				if i >= healthySteps {
					v[i] = "3"
				}
			}
			result = append(result, Series{counterName, strings.Join(v, " ")})
		}
	}

	return result, nil
}
