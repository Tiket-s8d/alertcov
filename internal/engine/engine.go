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

func matches(rule domain.Rule, alert domain.Alert) bool {
	if slices.Contains(rule.Match.AlertNames, alert.Name) {
		return true
	}
	if len(rule.Match.Labels) == 0 {
		return false
	}
	for k, v := range rule.Match.Labels {
		if alert.Labels[k] != v {
			return false
		}
	}
	return true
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
func selector(query string) (*metricsql.MetricExpr, error) {
	expr, err := metricsql.Parse(query)
	if err != nil {
		return nil, err
	}
	b, ok := expr.(*metricsql.BinaryOpExpr)
	if !ok || b.Bool {
		return nil, fmt.Errorf("unsupported alert condition")
	}
	num, ok := b.Right.(*metricsql.NumberExpr)
	if !ok || !((b.Op == ">" && num.N == 0) || ((b.Op == ">=" || b.Op == "==") && num.N == 1)) {
		return nil, fmt.Errorf("unsupported crashloop threshold")
	}
	left := b.Left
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
		found := false
		for _, filter := range group {
			if filter.Label == "__name__" && filter.Value == metric && !filter.IsNegative && !filter.IsRegexp {
				found = true
			}
		}
		if !found {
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

func (e Engine) scope(ctx context.Context, w domain.Workload, a domain.Alert) ([]domain.Status, string) {
	result := make([]domain.Status, len(w.Containers))
	for i := range result {
		result[i] = domain.Unknown
	}
	if a.DatasourceType != "" && a.DatasourceType != "prometheus" {
		return result, "unsupported datasource"
	}
	m, err := selector(a.Query)
	if err != nil {
		return result, err.Error()
	}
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

func (e Engine) Evaluate(ctx context.Context, w domain.Workload, r domain.Rule, alerts []domain.Alert) domain.Scenario {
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
		if !matches(r, a) {
			continue
		}
		perContainer, reason := e.scope(ctx, w, a)
		h := health(a, e.Now)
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
		s.Candidates = append(s.Candidates, domain.Candidate{Alert: a.Name, Group: a.Group, ID: a.ID, Expression: a.Query, Targets: targets, Checks: []domain.Check{
			{Type: domain.Exists, Status: domain.Pass, Reason: "loaded matching alert"},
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
