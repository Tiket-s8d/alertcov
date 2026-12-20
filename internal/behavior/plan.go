package behavior

import (
	"fmt"
	"strconv"
	"time"

	"alertcov/internal/domain"
)

type checkpoint struct {
	name, want string
	at         time.Duration
}

type plan struct {
	rules, tests map[string]any
	cases        []checkpoint
}

func gcd(a, b time.Duration) time.Duration {
	for b > 0 {
		a, b = b, a%b
	}
	return a
}

func roundUp(d, interval time.Duration) time.Duration {
	return ((d + interval - 1) / interval) * interval
}

func buildPlan(r Request) (plan, error) {
	a, b := r.Alert, r.Spec.Behavior
	if err := domain.ValidateBehavior(r.Spec); err != nil {
		return plan{}, err
	}
	if b == nil {
		return plan{}, fmt.Errorf("missing YAML behavior for %s", r.Spec.Metric)
	}
	if a.For < 0 || a.For > 24*time.Hour || a.KeepFiringFor < 0 || a.KeepFiringFor > 24*time.Hour {
		return plan{}, fmt.Errorf("invalid or excessive alert duration")
	}
	if r.Labels["namespace"] == "" || r.Labels["pod"] == "" {
		return plan{}, fmt.Errorf("namespace and pod required")
	}
	groups := []any{}
	order := []string{}
	step := 15 * time.Second
	add := func(rule domain.Alert, record bool) error {
		if rule.Interval < time.Second || rule.Interval > time.Hour || rule.Interval%time.Second != 0 {
			return fmt.Errorf("unsupported evaluation interval %s", rule.Interval)
		}
		step = gcd(step, rule.Interval)
		name := fmt.Sprintf("g%d", len(order))
		item := map[string]any{"expr": rule.Query}
		if record {
			item["record"] = rule.Name
		} else {
			item["alert"] = rule.Name
			if rule.For > 0 {
				item["for"] = rule.For.String()
			}
			if rule.KeepFiringFor > 0 {
				item["keep_firing_for"] = rule.KeepFiringFor.String()
			}
		}
		if len(rule.Labels) > 0 {
			item["labels"] = rule.Labels
		}
		groups = append(groups, map[string]any{"name": name, "interval": rule.Interval.String(), "rules": []any{item}})
		order = append(order, name)
		return nil
	}
	for _, rec := range r.Recordings {
		if err := add(rec, true); err != nil {
			return plan{}, err
		}
	}
	if err := add(a, false); err != nil {
		return plan{}, err
	}
	spans := make([]phaseSpan, 0, len(b.Phases))
	var start, last time.Duration
	for _, phase := range b.Phases {
		var duration time.Duration
		if phase.After == "for" {
			duration = a.For
		} else {
			var err error
			duration, err = time.ParseDuration(phase.After)
			if err != nil || duration < 0 || duration > 24*time.Hour {
				return plan{}, fmt.Errorf("invalid phase duration %q", phase.After)
			}
		}
		if phase.KeepFiring {
			duration += a.KeepFiringFor
		}
		if phase.Within {
			last = start + duration.Truncate(a.Interval)
		} else {
			last = start + roundUp(duration, a.Interval)
		}
		spans = append(spans, phaseSpan{start: start, check: last})
		start = last + a.Interval
		if last/step >= 20000 {
			return plan{}, fmt.Errorf("test exceeds 20000 samples")
		}
	}
	if len(spans) == 0 {
		return plan{}, fmt.Errorf("no phases")
	}
	n := int(last/step) + 1
	const epoch = 946684800
	inputs, err := timelineSeries(r.Spec, r.Labels, epoch, step, spans, n, false)
	if err != nil {
		return plan{}, err
	}
	peers, err := timelineSeries(r.Spec, r.Labels, epoch, step, spans, n, true)
	if err != nil {
		return plan{}, err
	}
	inputs = append(inputs, peers...)
	for metric, labels := range r.Gates {
		gate, err := ConstantSeries(metric, labels, 1, n)
		if err != nil {
			return plan{}, err
		}
		inputs = append(inputs, gate)
		if len(peers) > 0 && labels["pod"] == r.Labels["pod"] {
			sibling := make(map[string]string, len(labels))
			for k, v := range labels {
				sibling[k] = v
			}
			sibling["pod"] += "-neighbor"
			if sibling["uid"] != "" {
				sibling["uid"] += "-neighbor"
			}
			g, err := ConstantSeries(metric, sibling, 1, n)
			if err != nil {
				return plan{}, err
			}
			inputs = append(inputs, g)
		}
	}
	seen := make(map[string]bool, len(inputs))
	for _, input := range inputs {
		if seen[input.Series] {
			return plan{}, fmt.Errorf("duplicate input series %s", input.Series)
		}
		seen[input.Series] = true
	}
	p := plan{rules: map[string]any{"groups": groups}}
	var assertions []any
	for i, phase := range b.Phases {
		span := spans[i]
		p.cases = append(p.cases, checkpoint{phase.Name, phase.Expect, span.check})
		selector := "alertname=" + strconv.Quote(a.Name) + `,alertstate="firing"`
		if phase.Scope != "all" {
			selector += ",namespace=" + strconv.Quote(r.Labels["namespace"]) + ",pod=" + strconv.Quote(r.Labels["pod"])
		}
		signal := "ALERTS{" + selector + "}"
		if phase.Within {
			signal = "max_over_time(" + signal + "[" + (span.check - span.start + time.Second).String() + "])"
		}
		expr := "clamp_max(count(" + signal + "), 1)"
		samples := []any{}
		if phase.Expect == "firing" {
			samples = append(samples, map[string]any{"labels": "{}", "value": 1})
		}
		assertions = append(assertions, map[string]any{"expr": expr, "eval_time": span.check.String(), "exp_samples": samples})
	}
	group := map[string]any{"interval": step.String(), "input_series": inputs, "metricsql_expr_test": assertions}
	p.tests = map[string]any{"rule_files": []string{"rules.yaml"}, "evaluation_interval": a.Interval.String(), "group_eval_order": order, "tests": []any{group}}
	return p, nil
}
