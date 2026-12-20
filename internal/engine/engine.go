package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

type MetricReader interface {
	QueryLabels(context.Context, string, time.Time) ([]map[string]string, error)
}

type Engine struct {
	LabelMappings []domain.LabelMapping
	Metrics       MetricReader
	ClusterLabel  string
	Now           time.Time
}

type MatchedAlert struct {
	alert        domain.Alert
	semantic     domain.SemanticSpec
	analysis     semanticAnalysis
	analysisErr  error
	hintSelector *metricsql.MetricExpr
	method       string
}

// MatchAlerts uses the query and its recording rules. Alert names and
// output labels cannot establish which failure the query detects.
func MatchAlerts(rule domain.Rule, alerts []domain.Alert, recordingRules ...domain.Alert) []MatchedAlert {
	var matches []MatchedAlert
	definitions := rule.SemanticDefinitions()
	recordings := indexRecordings(recordingRules)
	for _, alert := range alerts {
		if alert.DatasourceType != "" && alert.DatasourceType != "prometheus" {
			continue
		}
		expr, err := metricsql.Parse(alert.Query)
		if err != nil {
			continue
		}
		var match MatchedAlert
		for _, semantic := range definitions {
			if !containsSource(expr, semantic, recordings, map[string]bool{}) {
				continue
			}
			analysis, err := analyzeCondition(expr, semantic, recordings, map[string]bool{})
			if err == nil {
				err = requireJoinKeys(analysis, []string{"namespace", "pod"})
			}
			if err != nil {
				// A later alternative can still prove this expression.
				if match.method == "" {
					match = MatchedAlert{alert: alert, semantic: semantic, method: "expression_hint",
						analysisErr: err, hintSelector: directHintSelector(expr, semantic, recordings)}
				}
				continue
			}
			if !containsSource(analysis.selector, semantic, nil, map[string]bool{}) {
				continue
			}
			match = MatchedAlert{alert: alert, semantic: semantic, analysis: analysis, method: "expression"}
			if len(analysis.dependencies) > 0 {
				match.method = "recording_rule"
			}
			break
		}
		if match.method != "" {
			matches = append(matches, match)
		}
	}
	return matches
}

// CheckExpression runs the audit matcher on a standalone expression.
// It cannot establish scope or freshness without the live inventory.
func CheckExpression(rule domain.Rule, query string) error {
	matches := MatchAlerts(rule, []domain.Alert{{Query: query}})
	if len(matches) == 0 {
		return fmt.Errorf("no matching source for %s", rule.ID)
	}
	return matches[0].analysisErr
}

// For unsupported conditions only use direct source selectors to rule out
// targets. A recording rule could introduce a different source.
func directHintSelector(expr metricsql.Expr, sem domain.SemanticSpec, recordings recordingIndex) *metricsql.MetricExpr {
	selector := &metricsql.MetricExpr{}
	indirect := false
	metricsql.VisitAll(expr, func(node metricsql.Expr) {
		m, ok := node.(*metricsql.MetricExpr)
		if !ok {
			return
		}
		for _, group := range m.LabelFilterss {
			name := exactMetricName(group)
			if name != sem.Metric || len(recordings[name]) > 0 {
				indirect = true
			} else if possibleSource(group, sem) {
				selector.LabelFilterss = append(selector.LabelFilterss, group)
			}
		}
	})
	if indirect || len(selector.LabelFilterss) == 0 {
		return nil
	}
	return selector
}

func (a MatchedAlert) existenceCheck() domain.Check {
	if a.analysisErr != nil {
		return domain.Check{Type: domain.Exists, Status: domain.Unknown, Reason: "source metric found, alert condition unconfirmed"}
	}
	spec := a.semantic
	signal := spec.Metric
	spec = legacyDefaults(spec)
	switch {
	case spec.Window != "":
		signal = fmt.Sprintf("%s(%s[%s])", spec.Mode, spec.Metric, spec.WindowDescription())
	case spec.Mode == "age":
		signal = "time() - " + spec.Metric
	}
	signal += fmt.Sprintf(" %s %g", spec.Condition.Operator, spec.Condition.Value)
	for _, dependency := range a.analysis.matchedSignals {
		operand := dependency.Metric
		if len(dependency.Labels) > 0 {
			keys := make([]string, 0, len(dependency.Labels))
			for key := range dependency.Labels {
				keys = append(keys, key)
			}
			sort.Strings(keys)
			filters := make([]string, 0, len(keys))
			for _, key := range keys {
				filters = append(filters, key+"="+strconv.Quote(dependency.Labels[key]))
			}
			operand += "{" + strings.Join(filters, ",") + "}"
		}
		switch {
		case dependency.Function == "age":
			operand = "time() - " + operand
		case dependency.Window != "":
			operand = fmt.Sprintf("%s(%s[%s])", dependency.Function, operand, dependency.Window)
		}
		signal += fmt.Sprintf(" and %s %s %g", operand, dependency.Condition.Operator, dependency.Condition.Value)
	}
	reason := fmt.Sprintf("loaded alert matched by %s (criterion: %s)", a.method, signal)
	return domain.Check{Type: domain.Exists, Status: domain.Pass, Reason: reason}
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

func staticScope(a MatchedAlert, labels map[string]string) scopeResult {
	if a.analysisErr != nil {
		if a.hintSelector != nil && evalSelector(a.hintSelector, labels, false) == domain.Fail {
			return selectorResult(a.hintSelector, labels, false, domain.PodContext{}, nil)
		}
		return unknown("expression", a.analysisErr.Error())
	}
	result := selectorResult(a.analysis.selector, labels, false, domain.PodContext{}, nil)
	if result.status == domain.Fail {
		return result
	}
	for _, gates := range [][]labelGate{a.analysis.labelGates, a.analysis.podLabelGates} {
		for _, gate := range gates {
			// Only on(...) keys must agree across both sides.
			right := map[string]string{"__name__": gate.metric}
			for _, key := range gate.keys {
				if value := labels[key]; value != "" {
					right[key] = value
				}
			}
			if evalSelector(gate.selector, right, false) == domain.Fail {
				return selectorResult(gate.selector, right, false, domain.PodContext{}, nil)
			}
		}
	}
	return result
}

func (e Engine) scope(ctx context.Context, w domain.Workload, a MatchedAlert, result []scopeResult) string {
	if a.analysisErr != nil {
		var conflict *vectorMatchingError
		if errors.As(a.analysisErr, &conflict) {
			for i := range result {
				result[i] = scopeResult{status: domain.Fail}
				result[i].add(domain.Fail, "vector matching", conflict.Error())
			}
		}
		return a.analysisErr.Error()
	}
	gates := a.analysis.labelGates
	var dynamic []int
	for i, c := range w.Containers {
		if result[i].status == domain.Fail {
			continue
		}
		if result[i].status == domain.Pass && len(gates) == 0 {
			continue
		}
		labels := e.labels(w, c, a.semantic)
		if result[i].status == domain.Unknown || slices.ContainsFunc(gates, func(g labelGate) bool { return !g.hasKeys(labels) }) {
			dynamic = append(dynamic, i)
			continue
		}
		result[i].and(e.checkGates(ctx, w, gates, labels))
	}
	if len(dynamic) > 0 {
		rows, err := e.sourceRows(ctx, w, a.semantic)
		for _, i := range dynamic {
			result[i] = e.observedScope(ctx, w, w.Containers[i], a, rows, err)
		}
	}
	for _, gate := range a.analysis.podLabelGates {
		e.applyPodLabelGate(ctx, w, gate, result)
	}
	if len(dynamic) == 0 && len(gates) == 0 && len(a.analysis.podLabelGates) == 0 {
		return "static selector analysis"
	}
	return "selector and label checks per target"
}

func (e Engine) sourceRows(ctx context.Context, w domain.Workload, sem domain.SemanticSpec) ([]map[string]string, error) {
	if e.Metrics == nil {
		return nil, fmt.Errorf("VictoriaMetrics unavailable")
	}
	query := sem.Metric + "{namespace=" + strconv.Quote(w.Namespace)
	keys := make([]string, 0, len(sem.Labels))
	for key := range sem.Labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		query += "," + key + "=" + strconv.Quote(sem.Labels[key])
	}
	if e.ClusterLabel != "" {
		query += "," + e.ClusterLabel + "=" + strconv.Quote(w.Cluster)
	}
	query += "}"
	return e.Metrics.QueryLabels(ctx, query, e.Now)
}

func (e Engine) observedScope(ctx context.Context, w domain.Workload, c domain.Container, a MatchedAlert, rows []map[string]string, queryErr error) scopeResult {
	pod := w.Pods[c.Pod]
	var best scopeResult
	for _, row := range rows {
		if row["namespace"] != w.Namespace || row["pod"] != c.Pod || row["container"] != c.Name || row["__name__"] != a.semantic.Metric {
			continue
		}
		if (c.Reason != "" && row["reason"] != c.Reason) || (e.ClusterLabel != "" && row[e.ClusterLabel] != w.Cluster) {
			continue
		}
		valid := true
		for key, value := range a.semantic.Labels {
			if row[key] != value {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		if pod.UID != "" && row["uid"] != "" && pod.UID != row["uid"] {
			best.alternative(unknown(a.semantic.Metric, fmt.Sprintf("series uid=%q differs from current Pod uid=%q", row["uid"], pod.UID)))
			continue
		}
		if pod.NodeName != "" && row["node"] != "" && row["node"] != pod.NodeName {
			best.alternative(unknown(a.semantic.Metric, fmt.Sprintf("series node=%q, Pod scheduled on %q", row["node"], pod.NodeName)))
			continue
		}
		candidate := selectorResult(a.analysis.selector, row, true, pod, e.LabelMappings)
		if candidate.status != domain.Fail {
			candidate.and(e.checkGates(ctx, w, a.analysis.labelGates, row))
		}
		if candidate.status == domain.Pass {
			return candidate
		}
		best.alternative(candidate)
	}
	if best.status != "" {
		return best
	}
	reason := "no current source series for this target"
	if queryErr != nil {
		reason = "VictoriaMetrics: " + queryErr.Error()
	}
	missing := unknown(string(a.analysis.selector.AppendString(nil)), reason)
	for _, gate := range a.analysis.labelGates {
		missing.and(gate.unavailable(pod, "cannot resolve source join keys: "+strings.Join(gate.keys, ","), e.LabelMappings))
	}
	return missing
}

func (e Engine) labels(w domain.Workload, c domain.Container, semantic domain.SemanticSpec) map[string]string {
	labels := sourceLabels(semantic)
	if c.Reason != "" {
		labels["reason"] = c.Reason
	}
	labels["namespace"], labels["pod"], labels["container"] = w.Namespace, c.Pod, c.Name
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
	active := len(w.Containers)
	w.Containers = targetsFor(w, r)
	if r.Scope.Resource == "init_container" && active > 0 && len(w.Containers) == 0 {
		s.Status, s.Reason = domain.Skipped, "no init containers in active pods"
		return s
	}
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
	var excluded []scopeResult
	for _, a := range alerts {
		perContainer := make([]scopeResult, len(w.Containers))
		eligible := false
		for i, target := range w.Containers {
			perContainer[i] = staticScope(a, e.labels(w, target, a.semantic))
			eligible = eligible || perContainer[i].status != domain.Fail
		}
		if !eligible {
			if excluded == nil {
				excluded = perContainer
			}
			continue
		}
		reason := e.scope(ctx, w, a, perContainer)
		h := health(a.alert, e.Now)
		resolvedSelector := ""
		if a.analysisErr == nil && a.analysis.selector != nil {
			resolvedSelector = string(a.analysis.selector.AppendString(nil))
		}
		dependencies := make([]string, 0, len(a.analysis.dependencies))
		for _, recording := range a.analysis.dependencies {
			dependencies = append(dependencies, recording.Name)
			recordingHealth := health(recording, e.Now)
			if recordingHealth.Status == domain.Fail || (recordingHealth.Status == domain.Unknown && h.Status == domain.Pass) {
				h.Status = recordingHealth.Status
				h.Reason = "recording rule " + recording.Name + ": " + recordingHealth.Reason
			}
		}
		scopeStatus := domain.Pass
		exists := a.existenceCheck()
		counts := map[domain.Status]int{}
		targets := make([]domain.TargetFinding, 0, len(perContainer))
		for i, scope := range perContainer {
			status := scope.status
			if status == domain.Fail || scopeStatus == domain.Pass {
				scopeStatus = status
			}
			counts[status]++
			target := w.Containers[i]
			targets = append(targets, domain.TargetFinding{Container: target, Scope: status, Node: w.Pods[target.Pod].NodeName, Conditions: scope.checks})
			if h.Status == domain.Fail || status == domain.Fail {
				continue
			}
			if exists.Status == domain.Pass && h.Status == domain.Pass && status == domain.Pass {
				combined[i] = domain.Pass
			} else if combined[i] != domain.Pass {
				combined[i] = domain.Unknown
			}
		}
		s.Candidates = append(s.Candidates, domain.Candidate{Alert: a.alert.Name, Group: a.alert.Group, ID: a.alert.ID, Expression: a.alert.Query, ResolvedSelector: resolvedSelector, MatchMethod: a.method, RecordingRules: dependencies, Targets: targets, Checks: []domain.Check{
			exists,
			{Type: domain.Scope, Status: scopeStatus, Reason: fmt.Sprintf("%s (%d covered, %d excluded, %d unknown)", reason, counts[domain.Pass], counts[domain.Fail], counts[domain.Unknown])},
			h,
		}})
	}
	if len(s.Candidates) == 0 {
		s.Status, s.Reason = domain.Fail, "no matching loaded alert"
		if len(alerts) > 0 {
			s.Reason = "all matching alerts exclude this workload"
		}
		missing := domain.Candidate{Checks: []domain.Check{{Type: domain.Exists, Status: domain.Fail, Reason: s.Reason}, {Type: domain.Scope, Status: domain.Unknown, Reason: "no candidate"}, {Type: domain.Health, Status: domain.Unknown, Reason: "no candidate"}}}
		if excluded != nil {
			missing.Checks[1] = domain.Check{Type: domain.Scope, Status: domain.Fail, Reason: "excluded by static selectors"}
		}
		for i, target := range w.Containers {
			finding := domain.TargetFinding{Container: target, Scope: domain.Unknown, Node: w.Pods[target.Pod].NodeName}
			if excluded != nil {
				finding.Scope = domain.Fail
				for _, check := range excluded[i].checks {
					if check.Status == domain.Fail {
						check.Reason += " (example from excluded rules)"
						finding.Conditions = append(finding.Conditions, check)
					}
				}
			}
			missing.Targets = append(missing.Targets, finding)
		}
		s.Candidates = append(s.Candidates, missing)
		return s
	}
	s.Status = summarize(combined)
	for i, status := range combined {
		if status != domain.Pass {
			s.Reason += fmt.Sprintf("%s=%s; ", w.Containers[i].String(), status)
		}
	}
	if s.Status == domain.Pass {
		s.Reason = "every required target has a matching healthy alert"
	}
	return s
}
