package behavior

import (
	"fmt"
	"maps"
	"math"
	"strconv"
	"strings"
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
	if b == nil {
		return plan{}, fmt.Errorf("missing YAML behavior for %s", r.Spec.Metric)
	}
	if a.For < 0 || a.For > 24*time.Hour || a.KeepFiringFor < 0 || a.KeepFiringFor > 24*time.Hour {
		return plan{}, fmt.Errorf("invalid or excessive alert duration")
	}
	if r.Labels["namespace"] == "" || r.Labels["pod"] == "" {
		return plan{}, fmt.Errorf("namespace and pod required")
	}
	// Give each recording its own group and flush dependencies before the alert.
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
	recovery, err := time.ParseDuration(b.Recovery)
	if err != nil || recovery < time.Second || recovery > 24*time.Hour {
		return plan{}, fmt.Errorf("invalid recovery interval %q", b.Recovery)
	}
	// Events start on a rule evaluation. Keep the fault present through the
	// first evaluation at which the alert can have satisfied its for duration.
	start := roundUp(max(16*time.Minute, a.For+a.Interval), a.Interval)
	fire := start + roundUp(a.For, a.Interval)
	if b.Within != "" {
		within, err := time.ParseDuration(b.Within)
		if err != nil || within < time.Second || within > 24*time.Hour {
			return plan{}, fmt.Errorf("invalid firing deadline %q", b.Within)
		}
		fire = start + within.Truncate(a.Interval)
	}
	end := fire + a.Interval
	recovered := end + roundUp(recovery+a.KeepFiringFor, a.Interval)
	neighborStart := recovered + a.Interval
	neighborCheck := neighborStart + (fire - start)
	last := neighborCheck
	ordinaryRestart := r.Spec.Requires != nil && r.Spec.Requires.AlternativeCounter != "" && b.Kind == "binary"
	if ordinaryRestart {
		last += a.Interval + fire - start
	}
	// With a multi-event threshold, also reject alerts firing on one
	// fewer event. Use another target event after the isolation check.
	belowThreshold := b.Kind == "counter" && b.Failure > 1 && b.Failure == math.Trunc(b.Failure)
	if belowThreshold {
		last += a.Interval + fire - start
	}
	if last/step > 20000 {
		return plan{}, fmt.Errorf("test exceeds 20000 samples")
	}
	n := int(last/step) + 1
	const epoch = 946684800 // vmalert-tool test epoch, 2000-01-01 UTC
	inputs, err := Inputs(r.Spec, r.Labels, epoch, step, int(start/step), int((end-start)/step), int((last-end)/step))
	if err != nil {
		return plan{}, err
	}
	if belowThreshold {
		values := strings.Fields(inputs[0].Values)
		v, err := number(b.Healthy + b.Failure + b.Failure - 1)
		if err != nil {
			return plan{}, err
		}
		for i := int((neighborCheck + a.Interval) / step); i < len(values); i++ {
			values[i] = v
		}
		inputs[0].Values = strings.Join(values, " ")
	}
	if ordinaryRestart {
		// Simulate another termination on the target, now with a different
		// reason. The timestamp and restart count must both advance.
		at := neighborCheck + a.Interval
		for i, s := range inputs {
			metric, _, _ := strings.Cut(s.Series, "{")
			value := "0"
			switch metric {
			case r.Spec.Requires.AlternativeCounter:
				value = "4"
			case r.Spec.Requires.Metric:
				value = strconv.FormatInt(epoch+int64(at/time.Second), 10)
			case r.Spec.Metric:
				if i != 0 {
					value = "1"
				}
			}
			values := strings.Fields(s.Values)
			for j := int(at / step); j < len(values); j++ {
				values[j] = value
			}
			inputs[i].Values = strings.Join(values, " ")
		}
	}
	peer := maps.Clone(r.Labels)
	peer["pod"] += "-neighbor"
	if peer["uid"] != "" {
		peer["uid"] += "-neighbor"
	}
	neighbor, err := Inputs(r.Spec, peer, epoch, step, int(neighborStart/step), int((last-neighborStart)/step)+1, 0)
	if err != nil {
		return plan{}, err
	}
	inputs = append(inputs, neighbor...)
	for metric, labels := range r.Gates {
		gate, err := ConstantSeries(metric, labels, 1, n)
		if err != nil {
			return plan{}, err
		}
		inputs = append(inputs, gate)
		if labels["pod"] == r.Labels["pod"] {
			sibling := maps.Clone(labels)
			sibling["pod"] = peer["pod"]
			if sibling["uid"] != "" {
				sibling["uid"] = peer["uid"]
			}
			g, err := ConstantSeries(metric, sibling, 1, n)
			if err != nil {
				return plan{}, err
			}
			inputs = append(inputs, g)
		}
	}
	p := plan{rules: map[string]any{"groups": groups}, cases: []checkpoint{
		{"healthy", "inactive", start - a.Interval},
		{"failure", "firing", fire},
		{"recovery", "inactive", recovered},
		{"neighbor", "inactive", neighborCheck},
	}}
	if belowThreshold {
		p.cases = append(p.cases, checkpoint{"below_threshold", "inactive", last})
	}
	if ordinaryRestart {
		p.cases = append(p.cases, checkpoint{"ordinary_restart", "inactive", last})
	}
	// Query the real firing state, preserving the original alert's identity
	// over time. No rewriting its expression or synthesizing a PASS from AST.
	var assertions []any
	for _, c := range p.cases {
		selector := "alertname=" + strconv.Quote(a.Name) + `,alertstate="firing"`
		if c.name != "healthy" && c.name != "recovery" {
			selector += ",namespace=" + strconv.Quote(r.Labels["namespace"]) + ",pod=" + strconv.Quote(r.Labels["pod"])
		}
		signal := "ALERTS{" + selector + "}"
		if b.Within != "" && c.name != "recovery" && c.name != "healthy" {
			// Include the evaluation on which the event started. The extra
			// second crosses the open left boundary of the range selector.
			signal = "max_over_time(" + signal + "[" + (fire - start + time.Second).String() + "])"
		}
		expr := "clamp_max(count(" + signal + "), 1)"
		samples := []any{}
		if c.want == "firing" {
			samples = append(samples, map[string]any{"labels": "{}", "value": 1})
		}
		assertions = append(assertions, map[string]any{"expr": expr, "eval_time": c.at.String(), "exp_samples": samples})
	}
	group := map[string]any{"interval": step.String(), "input_series": inputs, "metricsql_expr_test": assertions}
	p.tests = map[string]any{"rule_files": []string{"rules.yaml"}, "evaluation_interval": a.Interval.String(), "group_eval_order": order, "tests": []any{group}}
	return p, nil
}
