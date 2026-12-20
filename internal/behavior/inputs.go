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

type phaseSpan struct {
	start, check time.Duration
}

// timelineSeries expands the values declared for each phase on the common sample grid.
func timelineSeries(s domain.SemanticSpec, labels map[string]string, epoch int64, step time.Duration, spans []phaseSpan, count int, peer bool) ([]Series, error) {
	target := make(map[string]string, len(labels)+len(s.Labels))
	for k, v := range labels {
		target[k] = v
	}
	if peer {
		target["pod"] += "-neighbor"
		if target["uid"] != "" {
			target["uid"] += "-neighbor"
		}
	}
	var result []Series
	for _, input := range s.Behavior.Series {
		tokens := input.Values
		if peer {
			tokens = input.PeerValues
			if len(tokens) == 0 {
				continue
			}
		}
		metric := input.Metric
		ls := make(map[string]string, len(target)+len(s.Labels)+len(input.Labels))
		for k, v := range target {
			ls[k] = v
		}
		if metric != "" && metric != "$source" && metric != s.Metric {
			for k := range s.Labels {
				delete(ls, k)
			}
			delete(ls, "reason")
		} else {
			metric = s.Metric
			for k, v := range s.Labels {
				ls[k] = v
			}
			if len(s.Alternatives) > 0 {
				found := false
				for _, reason := range s.Alternatives {
					if ls["reason"] == reason {
						found = true
					}
				}
				if !found {
					ls["reason"] = s.Alternatives[0]
				}
			}
		}
		for k, v := range input.Labels {
			ls[k] = v
		}
		name, err := seriesName(metric, ls)
		if err != nil {
			return nil, err
		}
		if len(tokens) != len(spans) {
			return nil, fmt.Errorf("series %s has %d values for %d phases", metric, len(tokens), len(spans))
		}
		samples := make([]domain.Sample, len(tokens))
		for i, token := range tokens {
			samples[i], err = domain.ParseSample(token)
			if err != nil {
				return nil, err
			}
		}
		values := make([]string, count)
		phase := 0
		for i := range values {
			at := time.Duration(i) * step
			for phase+1 < len(spans) && at >= spans[phase+1].start {
				phase++
			}
			sample := samples[phase]
			switch sample.Kind {
			case "number":
				values[i], err = number(sample.Number)
			case "stale":
				values[i] = "stale"
			case "hold":
				if i == 0 {
					return nil, fmt.Errorf("hold requires a previous sample in %s", metric)
				}
				values[i] = values[i-1]
			case "now", "start":
				stamp := at
				if sample.Kind == "start" {
					stamp = spans[phase].start
				}
				stamp += sample.Offset
				values[i] = strconv.FormatFloat(float64(epoch)+stamp.Seconds(), 'f', -1, 64)
			default:
				return nil, fmt.Errorf("unsupported sample %q", sample.Kind)
			}
			if err != nil {
				return nil, err
			}
		}
		result = append(result, Series{name, strings.Join(values, " ")})
	}
	return result, nil
}
