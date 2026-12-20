package behavior

import (
	"errors"
	"fmt"
	"regexp"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

// ErrNotCandidate indicates that the alert has no path to the requested source.
var ErrNotCandidate = errors.New("alert does not reference the requested metric")

var ErrMissingDependency = errors.New("alert lacks required input")

type Discovery struct {
	Filters    []Gate
	Recordings []domain.Alert
	Gates      []string
	Sources    []*metricsql.MetricExpr
}

type Gate struct {
	Keys  []string
	Right metricsql.Expr
}

// selectorName accepts only selectors with one unambiguous exact metric name.
func selectorName(m *metricsql.MetricExpr) string {
	name := ""
	for _, group := range m.LabelFilterss {
		n := ""
		for _, f := range group {
			if f.Label != "__name__" || f.IsNegative {
				continue
			}
			if f.IsRegexp {
				re, err := regexp.Compile(f.Value)
				if err != nil {
					continue
				}
				literal, complete := re.LiteralPrefix()
				if !complete {
					continue
				}
				n = literal
			} else {
				n = f.Value
			}
			break
		}
		if n == "" || (name != "" && name != n) {
			return ""
		}
		name = n
	}
	return name
}

func datasourceOK(a domain.Alert) bool {
	return a.DatasourceType == "" || a.DatasourceType == "prometheus"
}

// Discover follows exact recording names and preserves the parsed source nodes.
// A gate is limited to a bare selector, or selector == 1, on the right of
// "and on(...)". Other unknown inputs require their own recording rule.
func Discover(alert domain.Alert, recordings []domain.Alert, spec domain.SemanticSpec) (Discovery, error) {
	spec, err := domain.NormalizeLegacy(spec)
	if err != nil {
		return Discovery{}, err
	}
	inputs := map[string]bool{spec.Metric: true}
	for _, d := range spec.Dependencies {
		for _, s := range d.AnyOf {
			inputs[s.Metric] = true
		}
	}
	if spec.Behavior != nil {
		for _, s := range spec.Behavior.Series {
			if s.Metric != "" && s.Metric != "$source" {
				inputs[s.Metric] = true
			}
		}
	}
	index := make(map[string][]domain.Alert)
	for _, r := range recordings {
		index[r.Name] = append(index[r.Name], r)
	}
	root, err := metricsql.Parse(alert.Query)
	if err != nil {
		return Discovery{}, fmt.Errorf("parse alert %q: %w", alert.Name, err)
	}
	// First establish candidacy, allowing unrelated broken branches to remain
	// irrelevant to alerts which do not reference this source.
	seen := map[string]bool{}
	var mentions func(metricsql.Expr) bool
	mentions = func(expr metricsql.Expr) bool {
		found := false
		metricsql.VisitAll(expr, func(node metricsql.Expr) {
			m, ok := node.(*metricsql.MetricExpr)
			if !ok || found {
				return
			}
			n := selectorName(m)
			if n == spec.Metric && n != "" {
				found = true
				return
			}
			// A broad name matcher may include the source. Treat it as a
			// candidate so the strict pass can report the ambiguity.
			for _, group := range m.LabelFilterss {
				for _, f := range group {
					if f.Label == "__name__" && !f.IsNegative && f.IsRegexp {
						if matched, _ := regexp.MatchString("^(?:"+f.Value+")$", spec.Metric); matched && spec.Metric != "" {
							found = true
							return
						}
					}
				}
			}
			if n == "" || seen[n] {
				return
			}
			seen[n] = true
			for _, r := range index[n] {
				if child, e := metricsql.Parse(r.Query); e == nil && mentions(child) {
					found = true
					return
				}
			}
		})
		return found
	}
	if !mentions(root) {
		return Discovery{}, ErrNotCandidate
	}
	if !datasourceOK(alert) {
		return Discovery{}, fmt.Errorf("alert %q has unsupported datasource %q", alert.Name, alert.DatasourceType)
	}
	var out Discovery
	used := map[string]bool{}
	state := map[string]int{}
	gates := map[string]bool{}
	var walk func(metricsql.Expr) error
	walk = func(expr metricsql.Expr) error {
		gateNodes := map[*metricsql.MetricExpr]Gate{}
		metricsql.VisitAll(expr, func(node metricsql.Expr) {
			b, ok := node.(*metricsql.BinaryOpExpr)
			if !ok || b.Op != "and" || b.GroupModifier.Op != "on" || b.JoinModifier.Op != "" {
				return
			}
			rhs := b.Right
			if cmp, ok := rhs.(*metricsql.BinaryOpExpr); ok && cmp.Op == "==" && !cmp.Bool && cmp.GroupModifier.Op == "" && cmp.JoinModifier.Op == "" {
				if n, ok := cmp.Right.(*metricsql.NumberExpr); ok && n.N == 1 {
					rhs = cmp.Left
				}
			}
			if m, ok := rhs.(*metricsql.MetricExpr); ok {
				gateNodes[m] = Gate{Keys: b.GroupModifier.Args, Right: b.Right}
			}
		})
		var walkErr error
		metricsql.VisitAll(expr, func(node metricsql.Expr) {
			if walkErr != nil {
				return
			}
			m, ok := node.(*metricsql.MetricExpr)
			if !ok {
				return
			}
			n := selectorName(m)
			used[n] = true
			gate, isGate := gateNodes[m]
			switch {
			case n == "":
				walkErr = fmt.Errorf("selector %s lacks a single exact metric name", m.AppendString(nil))
			case len(index[n]) != 0 && inputs[n]:
				walkErr = fmt.Errorf("ambiguous input %q also has a recording rule", n)
			case n == spec.Metric:
				out.Sources = append(out.Sources, m)
			case inputs[n]:
				return
			case len(index[n]) > 0:
				if len(index[n]) != 1 {
					walkErr = fmt.Errorf("ambiguous recording %q", n)
					return
				}
				if state[n] == 1 {
					walkErr = fmt.Errorf("recording dependency cycle at %q", n)
					return
				}
				if state[n] == 2 {
					return
				}
				r := index[n][0]
				if !datasourceOK(r) {
					walkErr = fmt.Errorf("recording %q has unsupported datasource %q", n, r.DatasourceType)
					return
				}
				child, e := metricsql.Parse(r.Query)
				if e != nil {
					walkErr = fmt.Errorf("parse recording %q: %w", n, e)
					return
				}
				state[n] = 1
				if e = walk(child); e != nil {
					walkErr = e
					return
				}
				state[n] = 2
				out.Recordings = append(out.Recordings, r)
			case isGate:
				out.Filters = append(out.Filters, gate)
				if !gates[n] {
					gates[n] = true
					out.Gates = append(out.Gates, n)
				}
			default:
				walkErr = fmt.Errorf("unresolved input metric %q", n)
			}
		})
		return walkErr
	}
	if err := walk(root); err != nil {
		return Discovery{}, err
	}
	for i, group := range spec.Dependencies {
		var names []string
		found := false
		for _, signal := range group.AnyOf {
			if used[signal.Metric] {
				found = true
				break
			}
			names = append(names, signal.Metric)
		}
		if !found {
			return out, fmt.Errorf("%w for dependencies[%d], expected one of %v", ErrMissingDependency, i, names)
		}
	}
	return out, nil
}
