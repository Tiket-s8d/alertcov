package engine

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"alertcov/internal/behavior"
	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

// BehaviorPlan is independent of static expression acceptance. The AST
// identifies inputs only. Each candidate runs with its original expression.
type BehaviorPlan struct {
	rule       domain.Rule
	candidates []behaviorCandidate
}
type behaviorCandidate struct {
	alert domain.Alert
	spec  domain.SemanticSpec
	deps  behavior.Discovery
	gates []labelGate
	err   error
}

func PrepareBehavior(rule domain.Rule, inventory domain.Inventory) BehaviorPlan {
	p := BehaviorPlan{rule: rule}
	seen := map[*domain.BehaviorSpec]bool{}
	recordings := indexRecordings(inventory.Recordings)
	for _, spec := range rule.SemanticDefinitions() {
		// Multiple functions from the same branch share one test sequence.
		if spec.Behavior != nil && seen[spec.Behavior] {
			continue
		}
		seen[spec.Behavior] = true
		for _, a := range inventory.Alerts {
			if a.DatasourceType != "" && a.DatasourceType != "prometheus" {
				continue
			}
			expr, err := metricsql.Parse(a.Query)
			if err != nil || !containsSource(expr, spec, recordings, map[string]bool{}) {
				continue
			}
			d, err := behavior.Discover(a, inventory.Recordings, spec)
			if errors.Is(err, behavior.ErrNotCandidate) {
				continue
			}
			c := behaviorCandidate{alert: a, spec: spec, deps: d, err: err}
			for _, f := range d.Filters {
				g, err := parseLabelGate(f.Keys, f.Right, recordings)
				if err != nil || len(g.keys) == 0 {
					c.err = fmt.Errorf("unsupported gate %s", f.Right.AppendString(nil))
					break
				}
				c.gates = append(c.gates, g)
			}
			p.candidates = append(p.candidates, c)
		}
	}
	return p
}

// Fixture provides labels only in local file mode. An empty fixture uses
// the identities from the synthetic workload and no external label series.
type Fixture struct {
	Labels map[string]string            `yaml:"labels"`
	Gates  map[string]map[string]string `yaml:"gates"`
}

func (e Engine) behaviorGate(ctx context.Context, w domain.Workload, g labelGate, labels map[string]string, fixture *Fixture) (map[string]string, scopeResult) {
	if !g.hasKeys(labels) {
		return nil, unknown(g.describe(), "missing source join keys: "+strings.Join(g.keys, ","))
	}
	var rows []map[string]string
	if fixture != nil {
		row := maps.Clone(fixture.Gates[g.metric])
		if row == nil {
			return nil, unknown(g.describe(), "gate labels missing in fixture")
		}
		row["__name__"] = g.metric
		rows = []map[string]string{row}
	} else {
		if e.Metrics == nil {
			return nil, unknown(g.describe(), "no metric reader")
		}
		query := g.metric + "{" + g.queryKeys(labels) + "}"
		if g.requireOne {
			query += " == 1"
		}
		var err error
		rows, err = e.Metrics.QueryLabels(ctx, query, e.Now)
		if err != nil {
			return nil, unknown(g.describe(), err.Error())
		}
	}
	var best scopeResult
	for _, row := range rows {
		if !g.hasKeys(row) || slices.ContainsFunc(g.keys, func(k string) bool { return labels[k] != row[k] }) {
			continue
		}
		s := e.matchGateRows(w, g, labels, []map[string]string{row})
		if s.status == domain.Pass {
			m := maps.Clone(row)
			delete(m, "__name__")
			return m, s
		}
		best.alternative(s)
	}
	if best.status == "" {
		best = unknown(g.describe(), "no matching gate series")
	}
	return nil, best
}

func (e Engine) behaviorInputs(ctx context.Context, w domain.Workload, target domain.Container, c behaviorCandidate, fixture *Fixture) (behavior.Request, scopeResult) {
	req := behavior.Request{Alert: c.alert, Recordings: c.deps.Recordings, Spec: c.spec}
	if c.err != nil {
		return req, unknown("inputs", c.err.Error())
	}
	if c.spec.Behavior == nil {
		return req, unknown("inputs", "rule has no behavior definition")
	}
	labels := e.labels(w, target, c.spec)
	if target.Name == "" {
		delete(labels, "container")
	}
	if fixture != nil {
		for key, v := range fixture.Labels {
			if _, exists := labels[key]; exists && labels[key] != v {
				return req, unknown("fixture", "conflicting source label "+key)
			}
			labels[key] = v
		}
	}
	pod := w.Pods[target.Pod]
	match := func(row map[string]string, complete bool) scopeResult {
		var best scopeResult
		for _, source := range c.deps.Sources {
			best.alternative(selectorResult(source, row, complete, pod, e.LabelMappings))
		}
		return best
	}
	initial := match(labels, false)
	if initial.status == domain.Fail {
		return req, initial
	}
	rows := []map[string]string{labels}
	dynamic := initial.status == domain.Unknown || slices.ContainsFunc(c.gates, func(g labelGate) bool { return !g.hasKeys(labels) })
	if dynamic && fixture == nil {
		var err error
		rows, err = e.sourceRows(ctx, w, c.spec)
		if err != nil {
			return req, unknown(c.spec.Metric, err.Error())
		}
	}
	var best scopeResult
	for _, row := range rows {
		if !mapsMatchLabels(labels, row) {
			continue
		}
		if pod.UID != "" && row["uid"] != "" && pod.UID != row["uid"] {
			continue
		}
		if pod.NodeName != "" && row["node"] != "" && row["node"] != pod.NodeName {
			continue
		}
		scope := match(row, fixture == nil && dynamic)
		gates := map[string]map[string]string{}
		if scope.status == domain.Pass {
			for _, g := range c.gates {
				found, res := e.behaviorGate(ctx, w, g, row, fixture)
				scope.and(res)
				if res.status != domain.Pass {
					break
				}
				if existing, ok := gates[g.metric]; ok && !maps.Equal(existing, found) {
					scope.and(unknown(g.describe(), "multiple distinct gate rows required"))
					break
				}
				gates[g.metric] = found
			}
		}
		if scope.status == domain.Pass {
			req.Labels = maps.Clone(row)
			delete(req.Labels, "__name__")
			req.Gates = gates
			return req, scope
		}
		best.alternative(scope)
	}
	if best.status == "" {
		best = unknown(c.spec.Metric, "no current series for target and required join keys")
	}
	return req, best
}

func mapsMatchLabels(expected, actual map[string]string) bool {
	for k, v := range expected {
		if actual[k] != v {
			return false
		}
	}
	return true
}

func (e Engine) EvaluateBehavior(ctx context.Context, w domain.Workload, p BehaviorPlan, runner behavior.Runner, fixture *Fixture) domain.Scenario {
	r := p.rule
	targets := targetsFor(w, r)
	if len(targets) == 0 || len(p.candidates) == 0 {
		return e.Evaluate(ctx, w, r, nil)
	}
	s := domain.Scenario{RuleID: r.ID, Severity: r.Severity}
	combined := make([]domain.Status, len(targets))
	for i := range combined {
		combined[i] = domain.Fail
	}
	for _, c := range p.candidates {
		if ctx.Err() != nil {
			break
		}
		a := c.alert
		candidate := domain.Candidate{Alert: a.Name, Group: a.Group, ID: a.ID, Expression: a.Query, MatchMethod: "behavior"}
		if errors.Is(c.err, behavior.ErrMissingDependency) {
			candidate.Checks = []domain.Check{{Type: domain.Exists, Status: domain.Fail, Reason: c.err.Error()}}
			s.Candidates = append(s.Candidates, candidate)
			continue
		}
		h := health(a, e.Now)
		for _, rec := range c.deps.Recordings {
			candidate.RecordingRules = append(candidate.RecordingRules, rec.Name)
			rh := health(rec, e.Now)
			if rh.Status == domain.Fail || (rh.Status == domain.Unknown && h.Status == domain.Pass) {
				h.Status = rh.Status
				h.Reason = "recording rule " + rec.Name + ": " + rh.Reason
			}
		}
		if fixture != nil {
			h = domain.Check{Type: domain.Health, Status: domain.Skipped, Reason: "offline file, live health not evaluated"}
		}
		var scopes, results []domain.Status
		for i, target := range targets {
			if ctx.Err() != nil {
				break
			}
			req, scope := e.behaviorInputs(ctx, w, target, c, fixture)
			f := domain.TargetFinding{Container: target, Node: w.Pods[target.Pod].NodeName, Scope: scope.status, Conditions: scope.checks, Behavior: domain.Skipped}
			status := scope.status
			if scope.status == domain.Pass {
				checks := runner.Run(ctx, req)
				f.Conditions = append(f.Conditions, checks...)
				statuses := make([]domain.Status, 0, len(checks))
				for _, check := range checks {
					statuses = append(statuses, check.Status)
				}
				if len(statuses) == 0 {
					statuses = append(statuses, domain.Unknown)
				}
				f.Behavior = summarize(statuses)
				status = f.Behavior
			}
			scopes = append(scopes, scope.status)
			if f.Behavior != domain.Skipped {
				results = append(results, f.Behavior)
			}
			if fixture == nil {
				status = summarize([]domain.Status{status, h.Status})
			}
			if status == domain.Pass || (status == domain.Unknown && combined[i] != domain.Pass) {
				combined[i] = status
			}
			candidate.Targets = append(candidate.Targets, f)
		}
		resultStatus := domain.Skipped
		if len(results) != 0 {
			resultStatus = summarize(results)
		}
		candidate.Checks = []domain.Check{
			{Type: domain.Exists, Status: domain.Pass, Reason: "candidate references " + c.spec.Metric},
			{Type: domain.Scope, Status: summarize(scopes), Reason: "source selectors and join labels per target"},
			h,
			{Type: "alert_behavior", Status: resultStatus, Reason: fmt.Sprintf("vmalert-tool evaluated %d of %d targets", len(results), len(targets))},
		}
		s.Candidates = append(s.Candidates, candidate)
	}
	s.Status = summarize(combined)
	if s.Status == domain.Pass {
		s.Reason = "every target passed behavior checks"
	} else {
		for i, status := range combined {
			if status != domain.Pass {
				s.Reason += fmt.Sprintf("%s=%s; ", targets[i].String(), status)
			}
		}
	}
	return s
}
