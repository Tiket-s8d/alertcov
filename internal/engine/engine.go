package engine

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

const metric = "kube_pod_container_status_waiting_reason"

type MetricReader interface {
	QueryLabels(context.Context, string, time.Time) ([]map[string]string, error)
}

type Engine struct {
	Metrics      MetricReader
	ClusterLabel string
	Now          time.Time
}

func metadataMatch(rule domain.Rule, alert domain.Alert) string {
	if slices.Contains(rule.Match.AlertNames, alert.Name) {
		return "name"
	}
	if len(rule.Match.Labels) == 0 {
		return ""
	}
	for k, v := range rule.Match.Labels {
		if alert.Labels[k] != v {
			return ""
		}
	}
	return "labels"
}

type MatchedAlert struct {
	alert       domain.Alert
	selector    *metricsql.MetricExpr
	analysisErr error
	method      string
	exists      domain.Status
}

// MatchAlerts parses each rule once before auditing workloads.
func MatchAlerts(rule domain.Rule, alerts []domain.Alert) []MatchedAlert {
	var matches []MatchedAlert
	for _, alert := range alerts {
		method := metadataMatch(rule, alert)
		if method == "" && !rule.Match.Expression {
			continue
		}
		match := MatchedAlert{alert: alert, method: method, exists: domain.Pass}
		if alert.DatasourceType != "" && alert.DatasourceType != "prometheus" {
			match.analysisErr = fmt.Errorf("unsupported datasource")
		} else {
			expr, err := metricsql.Parse(alert.Query)
			match.analysisErr = err
			if err == nil {
				match.selector, match.analysisErr = selector(expr)
				if rule.Match.Expression {
					switch {
					case match.selector != nil && containsCrashloop(match.selector):
						match.method = "expression"
					case match.method == "" && match.analysisErr != nil && containsCrashloop(expr):
						match.method, match.exists = "expression_hint", domain.Unknown
					}
				}
			}
		}
		if match.method != "" {
			matches = append(matches, match)
		}
	}
	return matches
}

// The crashloop metric and reason must refer to the same selector branch.
// Unsupported expression shapes only supply a possible match.
func containsCrashloop(expr metricsql.Expr) bool {
	found := false
	metricsql.VisitAll(expr, func(node metricsql.Expr) {
		m, ok := node.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		labels := map[string]string{"__name__": metric, "reason": "CrashLoopBackOff"}
		for _, group := range m.LabelFilterss {
			if hasCrashloopMetric(group) && evalFilters(group, labels, false) != domain.Fail {
				found = true
			}
		}
	})
	return found
}

func hasCrashloopMetric(group []metricsql.LabelFilter) bool {
	for _, filter := range group {
		if filter.Label == "__name__" && filter.Value == metric && !filter.IsNegative && !filter.IsRegexp {
			return true
		}
	}
	return false
}

func health(a domain.Alert, now time.Time) domain.Check {
	c := domain.Check{Type: domain.Health, Status: domain.Unknown, Reason: "evaluation information unavailable"}
	if a.LastError != "" || a.Health == "err" || a.Health == "error" {
		c.Status, c.Reason = domain.Fail, "evaluation error: "+a.LastError
		return c
	}
	if a.LastEvaluation.IsZero() || a.Interval <= 0 || a.LastEvaluation.After(now.Add(30*time.Second)) {
		return c
	}
	if now.Sub(a.LastEvaluation) > 2*a.Interval+30*time.Second {
		c.Status, c.Reason = domain.Fail, "last evaluation is overdue"
		return c
	}
	if a.Health == "ok" {
		c.Status, c.Reason = domain.Pass, "last evaluation succeeded within freshness window"
	}
	return c
}

// selector recognizes only expressions with a direct, filtering crashloop condition.
func selector(expr metricsql.Expr) (*metricsql.MetricExpr, error) {
	b, ok := expr.(*metricsql.BinaryOpExpr)
	if !ok || b.Bool {
		return nil, fmt.Errorf("unsupported alert condition")
	}
	num, ok := b.Right.(*metricsql.NumberExpr)
	if !ok || !((b.Op == ">" && num.N == 0) || ((b.Op == ">=" || b.Op == "==") && num.N == 1)) {
		return nil, fmt.Errorf("unsupported crashloop threshold")
	}
	left := b.Left
	if aggr, ok := left.(*metricsql.AggrFuncExpr); ok {
		// Nonnegative values remain detectable with max and sum, provided that
		// individual pods remain identifiable and the sum is not compared to 1 exactly.
		validFunction := aggr.Name == "max" || (aggr.Name == "sum" && b.Op != "==")
		if !validFunction || len(aggr.Args) != 1 || aggr.Limit != 0 ||
			aggr.Modifier.Op != "by" || !slices.Contains(aggr.Modifier.Args, "namespace") ||
			!slices.Contains(aggr.Modifier.Args, "pod") {
			return nil, fmt.Errorf("unsupported aggregation")
		}
		left = aggr.Args[0]
	}
	if fn, ok := left.(*metricsql.FuncExpr); ok {
		if fn.Name != "max_over_time" || len(fn.Args) != 1 {
			return nil, fmt.Errorf("unsupported function %s", fn.Name)
		}
		rollup, ok := fn.Args[0].(*metricsql.RollupExpr)
		if !ok || rollup.Window == nil || rollup.Offset != nil || rollup.At != nil || rollup.ForSubquery() {
			return nil, fmt.Errorf("unsupported rollup")
		}
		left = rollup.Expr
	}
	m, ok := left.(*metricsql.MetricExpr)
	if !ok || len(m.LabelFilterss) == 0 {
		return nil, fmt.Errorf("unsupported expression or recording rule")
	}
	for _, group := range m.LabelFilterss {
		if !hasCrashloopMetric(group) {
			return nil, fmt.Errorf("unsupported metric selector")
		}
	}
	return m, nil
}

func evalFilters(group []metricsql.LabelFilter, labels map[string]string, complete bool) domain.Status {
	status := domain.Pass
	for _, filter := range group {
		value, known := labels[filter.Label]
		if !known && !complete {
			status = domain.Unknown
			continue
		}
		matched := value == filter.Value
		if filter.IsRegexp {
			re, err := metricsql.CompileRegexpAnchored(filter.Value)
			if err != nil {
				return domain.Unknown
			}
			matched = re.MatchString(value)
		}
		if filter.IsNegative {
			matched = !matched
		}
		if !matched {
			return domain.Fail
		}
	}
	return status
}

func evalSelector(m *metricsql.MetricExpr, labels map[string]string, complete bool) domain.Status {
	best := domain.Fail
	for _, group := range m.LabelFilterss {
		status := evalFilters(group, labels, complete)
		if status == domain.Pass {
			return status
		}
		if status == domain.Unknown {
			best = status
		}
	}
	return best
}

func (e Engine) scope(ctx context.Context, w domain.Workload, a MatchedAlert) ([]domain.Status, string) {
	result := make([]domain.Status, len(w.Containers))
	for i := range result {
		result[i] = domain.Unknown
	}
	if a.analysisErr != nil {
		return result, a.analysisErr.Error()
	}
	m := a.selector
	needsMetrics := false
	for i, c := range w.Containers {
		labels := e.labels(w, c)
		result[i] = evalSelector(m, labels, false)
		needsMetrics = needsMetrics || result[i] == domain.Unknown
	}
	if !needsMetrics || e.Metrics == nil {
		return result, "static selector analysis"
	}
	query := metric + "{namespace=" + strconv.Quote(w.Namespace) + ",reason=\"CrashLoopBackOff\""
	if e.ClusterLabel != "" {
		query += "," + e.ClusterLabel + "=" + strconv.Quote(w.Cluster)
	}
	query += "}"
	rows, err := e.Metrics.QueryLabels(ctx, query, e.Now)
	if err != nil {
		return result, "selector analysis; VictoriaMetrics: " + err.Error()
	}
	for i, c := range w.Containers {
		if result[i] != domain.Unknown {
			continue
		}
		for _, row := range rows {
			if row["namespace"] != w.Namespace || row["pod"] != c.Pod || row["container"] != c.Name || row["reason"] != "CrashLoopBackOff" {
				continue
			}
			if e.ClusterLabel != "" && row[e.ClusterLabel] != w.Cluster {
				continue
			}
			if evalSelector(m, row, true) == domain.Pass {
				result[i] = domain.Pass
				break
			}
		}
	}
	return result, "static selectors and observed VictoriaMetrics labels; missing evidence is UNKNOWN"
}

func (e Engine) labels(w domain.Workload, c domain.Container) map[string]string {
	labels := map[string]string{"__name__": metric, "namespace": w.Namespace, "pod": c.Pod, "container": c.Name, "reason": "CrashLoopBackOff"}
	if e.ClusterLabel != "" {
		labels[e.ClusterLabel] = w.Cluster
	}
	return labels
}

func summarize(statuses []domain.Status) domain.Status {
	best := domain.Pass
	for _, status := range statuses {
		if status == domain.Fail {
			return domain.Fail
		}
		if status == domain.Unknown {
			best = domain.Unknown
		}
	}
	return best
}

func (e Engine) Evaluate(ctx context.Context, w domain.Workload, r domain.Rule, alerts []MatchedAlert) domain.Scenario {
	s := domain.Scenario{RuleID: r.ID, Severity: r.Severity, Candidates: []domain.Candidate{}}
	if len(w.Containers) == 0 {
		s.Status, s.Reason = domain.Unknown, "no active regular containers were discovered"
		if w.Replicas == 0 {
			s.Status, s.Reason = domain.Skipped, "deployment scaled to zero with no active containers"
		}
		return s
	}
	combined := make([]domain.Status, len(w.Containers))
	for i := range combined {
		combined[i] = domain.Fail
	}
	for _, a := range alerts {
		perContainer, reason := e.scope(ctx, w, a)
		h := health(a.alert, e.Now)
		scopeStatus := summarize(perContainer)
		counts := map[domain.Status]int{}
		targets := make([]domain.TargetFinding, 0, len(perContainer))
		for i, status := range perContainer {
			counts[status]++
			targets = append(targets, domain.TargetFinding{Container: w.Containers[i], Scope: status})
			if h.Status == domain.Fail || status == domain.Fail {
				continue
			}
			if h.Status == domain.Pass && status == domain.Pass {
				combined[i] = domain.Pass
			} else if combined[i] != domain.Pass {
				combined[i] = domain.Unknown
			}
		}
		s.Candidates = append(s.Candidates, domain.Candidate{Alert: a.alert.Name, Group: a.alert.Group, ID: a.alert.ID, Expression: a.alert.Query, MatchMethod: a.method, Targets: targets, Checks: []domain.Check{
			{Type: domain.Exists, Status: a.exists, Reason: "loaded alert matched by " + a.method},
			{Type: domain.Scope, Status: scopeStatus, Reason: fmt.Sprintf("%s (%d covered, %d excluded, %d unknown)", reason, counts[domain.Pass], counts[domain.Fail], counts[domain.Unknown])},
			h,
		}})
	}
	if len(s.Candidates) == 0 {
		s.Status, s.Reason = domain.Fail, "no matching loaded alert"
		s.Candidates = append(s.Candidates, domain.Candidate{Checks: []domain.Check{{Type: domain.Exists, Status: domain.Fail, Reason: s.Reason}, {Type: domain.Scope, Status: domain.Unknown, Reason: "no candidate"}, {Type: domain.Health, Status: domain.Unknown, Reason: "no candidate"}}})
		return s
	}
	s.Status = summarize(combined)
	for i, status := range combined {
		if status != domain.Pass {
			s.Reason += fmt.Sprintf("%s/%s=%s; ", w.Containers[i].Pod, w.Containers[i].Name, status)
		}
	}
	if s.Status == domain.Pass {
		s.Reason = "every active regular container has a matching healthy alert"
	}
	return s
}
