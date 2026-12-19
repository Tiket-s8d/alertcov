package simulate

import (
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/VictoriaMetrics/metricsql"
)

type Series struct {
	Metric string            `yaml:"metric"`
	Labels map[string]string `yaml:"labels"`
	Values []float64         `yaml:"values"`
}
type Case struct {
	Expr    string   `yaml:"expr"`
	Step    string   `yaml:"step"`
	At      *int64   `yaml:"at"` // Unix seconds at the last sample, for time().
	Healthy []Series `yaml:"healthy"`
	Failure []Series `yaml:"failure"`
}
type Result struct{ HealthyFires, FailureFires bool }

type sample struct {
	labels map[string]string
	value  float64
}
type value struct {
	scalar *float64
	vector []sample
}

func Run(c Case) (Result, error) {
	step, err := time.ParseDuration(c.Step)
	if err != nil || step <= 0 || step%time.Millisecond != 0 {
		return Result{}, fmt.Errorf("invalid step %q", c.Step)
	}
	expr, err := metricsql.Parse(c.Expr)
	if err != nil {
		return Result{}, err
	}
	run := func(series []Series) (bool, error) {
		e := evaluator{series: series, step: step, at: c.At}
		if err := e.validate(); err != nil {
			return false, err
		}
		v, err := e.eval(expr)
		if err != nil {
			return false, err
		}
		if v.scalar != nil {
			return false, fmt.Errorf("expression must return a vector")
		}
		return len(v.vector) > 0, nil
	}
	h, err := run(c.Healthy)
	if err != nil {
		return Result{}, fmt.Errorf("healthy: %w", err)
	}
	f, err := run(c.Failure)
	if err != nil {
		return Result{}, fmt.Errorf("failure: %w", err)
	}
	return Result{h, f}, nil
}

type evaluator struct {
	series []Series
	step   time.Duration
	at     *int64
}

func labelsOf(s Series) map[string]string {
	m := map[string]string{"__name__": s.Metric}
	for k, v := range s.Labels {
		m[k] = v
	}
	return m
}
func key(m map[string]string) string {
	ks := make([]string, 0, len(m))
	for k, v := range m {
		if v != "" {
			ks = append(ks, k)
		}
	}
	sort.Strings(ks)
	var b strings.Builder
	for _, k := range ks {
		b.WriteString(strconv.Quote(k))
		b.WriteByte('=')
		b.WriteString(strconv.Quote(m[k]))
		b.WriteByte(',')
	}
	return b.String()
}
func (e evaluator) validate() error {
	if len(e.series) == 0 {
		return fmt.Errorf("at least one series required")
	}
	n := 0
	seen := map[string]bool{}
	for _, s := range e.series {
		if s.Metric == "" || len(s.Values) == 0 {
			return fmt.Errorf("metric and values required")
		}
		if _, ok := s.Labels["__name__"]; ok {
			return fmt.Errorf("__name__ must be supplied as metric")
		}
		if n == 0 {
			n = len(s.Values)
		} else if n != len(s.Values) {
			return fmt.Errorf("series lengths differ")
		}
		k := key(labelsOf(s))
		if seen[k] {
			return fmt.Errorf("duplicate series %s", k)
		}
		seen[k] = true
		for _, v := range s.Values {
			if math.IsNaN(v) || math.IsInf(v, 0) {
				return fmt.Errorf("non-finite sample")
			}
		}
	}
	return nil
}
func matches(m map[string]string, groups [][]metricsql.LabelFilter) (bool, error) {
	for _, group := range groups {
		good := true
		for _, f := range group {
			matched := m[f.Label] == f.Value
			if f.IsRegexp {
				re, err := metricsql.CompileRegexpAnchored(f.Value)
				if err != nil {
					return false, err
				}
				matched = re.MatchString(m[f.Label])
			}
			if f.IsNegative {
				matched = !matched
			}
			good = good && matched
		}
		if good {
			return true, nil
		}
	}
	return false, nil
}
func (e evaluator) selectSeries(m *metricsql.MetricExpr) ([]Series, error) {
	var out []Series
	for _, s := range e.series {
		ok, err := matches(labelsOf(s), m.LabelFilterss)
		if err != nil {
			return nil, err
		}
		if ok {
			out = append(out, s)
		}
	}
	return out, nil
}
func (e evaluator) eval(x metricsql.Expr) (value, error) {
	switch n := x.(type) {
	case *metricsql.NumberExpr:
		f := n.N
		return value{scalar: &f}, nil
	case *metricsql.MetricExpr:
		ss, err := e.selectSeries(n)
		if err != nil {
			return value{}, err
		}
		v := value{}
		for _, s := range ss {
			v.vector = append(v.vector, sample{labelsOf(s), s.Values[len(s.Values)-1]})
		}
		return v, nil
	case *metricsql.FuncExpr:
		if n.Name == "time" && len(n.Args) == 0 && !n.KeepMetricNames {
			if e.at == nil {
				return value{}, fmt.Errorf("time() requires 'at' in Unix seconds")
			}
			f := float64(*e.at)
			return value{scalar: &f}, nil
		}
		if n.KeepMetricNames || len(n.Args) != 1 {
			return value{}, fmt.Errorf("unsupported function %s", n.Name)
		}
		switch n.Name {
		case "increase", "rate", "max_over_time", "min_over_time", "avg_over_time", "sum_over_time":
		default:
			return value{}, fmt.Errorf("unsupported function %s", n.Name)
		}
		r, ok := n.Args[0].(*metricsql.RollupExpr)
		if !ok || r.Window == nil || r.Offset != nil || r.At != nil || r.Step != nil || r.ForSubquery() {
			return value{}, fmt.Errorf("expected fixed range selector")
		}
		m, ok := r.Expr.(*metricsql.MetricExpr)
		if !ok {
			return value{}, fmt.Errorf("range must contain a selector")
		}
		ms := r.Window.Duration(0)
		if ms <= 0 || ms%e.step.Milliseconds() != 0 {
			return value{}, fmt.Errorf("range must be a positive multiple of step")
		}
		intervals := ms / e.step.Milliseconds()
		ss, err := e.selectSeries(m)
		if err != nil {
			return value{}, err
		}
		v := value{}
		for _, s := range ss {
			if int64(len(s.Values)-1) < intervals {
				return value{}, fmt.Errorf("insufficient samples for %s range", n.Name)
			}
			a := s.Values[len(s.Values)-1-int(intervals):]
			f := a[0]
			switch n.Name {
			case "max_over_time", "min_over_time", "avg_over_time", "sum_over_time":
				// Range gauges use (t-window, t]. Only the counter calculation
				// below needs a baseline at the left endpoint.
				f = a[1]
				for _, p := range a[2:] {
					switch n.Name {
					case "max_over_time":
						f = max(f, p)
					case "min_over_time":
						f = min(f, p)
					default:
						f += p
					}
				}
				if n.Name == "avg_over_time" {
					f /= float64(len(a) - 1)
				}
			default:
				if f < 0 {
					return value{}, fmt.Errorf("negative counter")
				}
				f = 0
				for i := 1; i < len(a); i++ {
					if a[i] < 0 {
						return value{}, fmt.Errorf("negative counter")
					}
					if a[i] < a[i-1] {
						f += a[i]
					} else {
						f += a[i] - a[i-1]
					}
				}
				if n.Name == "rate" {
					f /= float64(ms) / 1000
				}
			}
			l := labelsOf(s)
			delete(l, "__name__")
			v.vector = append(v.vector, sample{l, f})
		}
		return v, nil
	case *metricsql.AggrFuncExpr:
		if len(n.Args) != 1 || n.Limit != 0 || (n.Modifier.Op != "" && n.Modifier.Op != "by") || (n.Name != "sum" && n.Name != "max") {
			return value{}, fmt.Errorf("unsupported aggregation %s", n.Name)
		}
		v, err := e.eval(n.Args[0])
		if err != nil {
			return value{}, err
		}
		if v.scalar != nil {
			return value{}, fmt.Errorf("aggregation requires vector")
		}
		groups := map[string]sample{}
		for _, s := range v.vector {
			l := map[string]string{}
			for _, k := range n.Modifier.Args {
				if x, ok := s.labels[k]; ok && x != "" {
					l[k] = x
				}
			}
			k := key(l)
			old, ok := groups[k]
			if !ok {
				groups[k] = sample{l, s.value}
			} else if n.Name == "sum" {
				old.value += s.value
				groups[k] = old
			} else if s.value > old.value {
				old.value = s.value
				groups[k] = old
			}
		}
		out := value{}
		for _, s := range groups {
			out.vector = append(out.vector, s)
		}
		return out, nil
	case *metricsql.BinaryOpExpr:
		return e.binary(n)
	default:
		return value{}, fmt.Errorf("unsupported expression %T", x)
	}
}
func matchingKey(labels map[string]string, mod metricsql.ModifierExpr) string {
	m := map[string]string{}
	if mod.Op == "on" {
		for _, k := range mod.Args {
			m[k] = labels[k]
		}
	} else {
		ignored := map[string]bool{"__name__": true}
		for _, k := range mod.Args {
			ignored[k] = true
		}
		for k, v := range labels {
			if !ignored[k] {
				m[k] = v
			}
		}
	}
	return key(m)
}
func compare(op string, a, b float64) (bool, bool) {
	switch op {
	case ">":
		return a > b, true
	case "<":
		return a < b, true
	case ">=":
		return a >= b, true
	case "<=":
		return a <= b, true
	case "==":
		return a == b, true
	case "!=":
		return a != b, true
	}
	return false, false
}
func arithmetic(op string, a, b float64) (float64, bool) {
	switch op {
	case "+":
		return a + b, true
	case "-":
		return a - b, true
	case "*":
		return a * b, true
	case "/":
		return a / b, true
	}
	return 0, false
}
func copyLabels(m map[string]string, dropName bool) map[string]string {
	out := map[string]string{}
	for k, v := range m {
		if !dropName || k != "__name__" {
			out[k] = v
		}
	}
	return out
}
func (e evaluator) binary(n *metricsql.BinaryOpExpr) (value, error) {
	if n.Bool || n.KeepMetricNames || n.JoinModifier.Op != "" || n.JoinModifierPrefix != nil || n.FillLeft != nil || n.FillRight != nil {
		return value{}, fmt.Errorf("unsupported binary modifiers")
	}
	if n.GroupModifier.Op != "" && n.GroupModifier.Op != "on" && n.GroupModifier.Op != "ignoring" {
		return value{}, fmt.Errorf("unsupported matching")
	}
	l, err := e.eval(n.Left)
	if err != nil {
		return value{}, err
	}
	r, err := e.eval(n.Right)
	if err != nil {
		return value{}, err
	}
	if n.Op == "and" {
		if l.scalar != nil || r.scalar != nil {
			return value{}, fmt.Errorf("and requires vectors")
		}
		keys := map[string]bool{}
		for _, s := range r.vector {
			keys[matchingKey(s.labels, n.GroupModifier)] = true
		}
		out := value{}
		for _, s := range l.vector {
			if keys[matchingKey(s.labels, n.GroupModifier)] {
				out.vector = append(out.vector, s)
			}
		}
		return out, nil
	}
	if n.GroupModifier.Op != "" {
		return value{}, fmt.Errorf("matching only supported for and")
	}
	_, cmp := compare(n.Op, 0, 0)
	_, arith := arithmetic(n.Op, 0, 1)
	if !cmp && !arith {
		return value{}, fmt.Errorf("unsupported operator %s", n.Op)
	}
	if l.scalar != nil && r.scalar != nil {
		if cmp {
			return value{}, fmt.Errorf("scalar comparison unsupported")
		}
		f, _ := arithmetic(n.Op, *l.scalar, *r.scalar)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return value{}, fmt.Errorf("non-finite arithmetic")
		}
		return value{scalar: &f}, nil
	}
	if l.scalar == nil && r.scalar == nil {
		return value{}, fmt.Errorf("vector-vector arithmetic and comparison unsupported")
	}
	vec := l.vector
	scalar := r.scalar
	reversed := false
	if l.scalar != nil {
		vec = r.vector
		scalar = l.scalar
		reversed = true
	}
	out := value{}
	for _, s := range vec {
		a, b := s.value, *scalar
		if reversed {
			a, b = b, a
		}
		if cmp {
			pass, _ := compare(n.Op, a, b)
			if pass {
				out.vector = append(out.vector, s)
			}
		} else {
			f, _ := arithmetic(n.Op, a, b)
			if math.IsNaN(f) || math.IsInf(f, 0) {
				return value{}, fmt.Errorf("non-finite arithmetic")
			}
			out.vector = append(out.vector, sample{copyLabels(s.labels, true), f})
		}
	}
	return out, nil
}
