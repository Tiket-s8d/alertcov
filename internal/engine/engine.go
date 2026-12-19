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
	alert        domain.Alert
	semantic     domain.SemanticSpec
	analysis     semanticAnalysis
	analysisErr  error
	hintSelector *metricsql.MetricExpr
	method       string
	exists       domain.Status
}

// MatchAlerts parses each rule once before auditing workloads.
func MatchAlerts(rule domain.Rule, alerts []domain.Alert, recordingRules ...domain.Alert) []MatchedAlert {
	var matches []MatchedAlert
	definitions := rule.SemanticDefinitions()
	recordings := indexRecordings(recordingRules)
	for _, alert := range alerts {
		method := metadataMatch(rule, alert)
		if method == "" && !rule.MatchesExpression() {
			continue
		}
		match := MatchedAlert{alert: alert, semantic: definitions[0], method: method, exists: domain.Pass}
		if alert.DatasourceType != "" && alert.DatasourceType != "prometheus" {
			match.analysisErr = fmt.Errorf("unsupported datasource")
		} else {
			expr, err := metricsql.Parse(alert.Query)
			match.analysisErr = err
			if err == nil {
				for i, semantic := range definitions {
					analysis, analysisErr := analyzeCondition(expr, semantic, recordings, map[string]bool{})
					if i == 0 {
						match.analysis, match.analysisErr = analysis, analysisErr
					}
					if !rule.MatchesExpression() {
						break
					}
					if analysisErr == nil && containsSource(analysis.selector, semantic, nil, map[string]bool{}) {
						match.semantic, match.analysis, match.analysisErr = semantic, analysis, nil
						match.exists = domain.Pass
						match.method = "expression"
						if len(match.analysis.dependencies) > 0 {
							match.method = "recording_rule"
						}
						break
					}
					if analysisErr != nil && containsSource(expr, semantic, recordings, map[string]bool{}) && match.method != "expression_hint" {
						match.semantic, match.analysis, match.analysisErr = semantic, analysis, analysisErr
						if method == "" {
							match.method, match.exists = "expression_hint", domain.Unknown
						}
					}
				}
				if match.analysisErr != nil && match.method != "" {
					match.hintSelector = directHintSelector(expr, match.semantic, recordings)
				}
			}
		}
		if match.method != "" {
			matches = append(matches, match)
		}
	}
	return matches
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

func staticScope(a MatchedAlert, labels map[string]string) domain.Status {
	if a.analysisErr != nil {
		if a.hintSelector != nil && evalSelector(a.hintSelector, labels, false) == domain.Fail {
			return domain.Fail
		}
		return domain.Unknown
	}
	status := evalSelector(a.analysis.selector, labels, false)
	if status == domain.Fail {
		return status
	}
	for _, gate := range a.analysis.labelGates {
		// Only labels listed in on(...) must agree across both sides.
		right := map[string]string{"__name__": gate.metric}
		for _, key := range gate.keys {
			if value := labels[key]; value != "" {
				right[key] = value
			}
		}
		if evalSelector(gate.selector, right, false) == domain.Fail {
			return domain.Fail
		}
	}
	for _, gate := range a.analysis.podLabelGates {
		right := map[string]string{"__name__": "kube_pod_labels", "pod": labels["pod"]}
		if gate.matchNamespace {
			right["namespace"] = labels["namespace"]
		}
		if evalSelector(gate.selector, right, false) == domain.Fail {
			return domain.Fail
		}
	}
	return status
}

func (e Engine) scope(ctx context.Context, w domain.Workload, a MatchedAlert, result []domain.Status) ([]domain.Status, string) {
	result, reason := e.sourceScope(ctx, w, a, result)
	for _, gate := range a.analysis.labelGates {
		reason += fmt.Sprintf("; and on(%s) %s", strings.Join(gate.keys, ","), gate.selector.AppendString(nil))
	}
	if a.analysisErr == nil {
		for _, gate := range a.analysis.podLabelGates {
			reason += "; " + e.applyPodLabelGate(ctx, w, gate, result)
		}
	}
	return result, reason
}

func (e Engine) sourceScope(ctx context.Context, w domain.Workload, a MatchedAlert, result []domain.Status) ([]domain.Status, string) {
	if a.analysisErr != nil {
		var conflict *vectorMatchingError
		if errors.As(a.analysisErr, &conflict) {
			for i := range result {
				result[i] = domain.Fail
			}
		}
		return result, a.analysisErr.Error()
	}
	m := a.analysis.selector
	gates := a.analysis.labelGates
	var gateErr error
	needsSource := make([]bool, len(result))
	needsMetrics := false
	for i, c := range w.Containers {
		if result[i] == domain.Fail {
			continue
		}
		if result[i] == domain.Pass && len(gates) == 0 {
			continue
		}
		labels := e.labels(w, c, a.semantic)
		if result[i] == domain.Unknown || slices.ContainsFunc(gates, func(g labelGate) bool { return !g.hasKeys(labels) }) {
			result[i] = domain.Unknown
			needsSource[i], needsMetrics = true, true
			continue
		}
		status, err := e.checkGates(ctx, w, gates, labels)
		result[i] = status
		if err != nil {
			gateErr = err
		}
	}
	if len(gates) > 0 && e.Metrics == nil {
		return result, "VictoriaMetrics unavailable for label matching"
	}
	if !needsMetrics && len(gates) > 0 {
		if gateErr != nil {
			return result, "VictoriaMetrics: " + gateErr.Error()
		}
		return result, "label matching; missing matching series are UNKNOWN"
	}
	if !needsMetrics || e.Metrics == nil {
		return result, "static selector analysis"
	}
	query := a.semantic.Metric + "{namespace=" + strconv.Quote(w.Namespace)
	keys := make([]string, 0, len(a.semantic.Labels))
	for key := range a.semantic.Labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		query += "," + key + "=" + strconv.Quote(a.semantic.Labels[key])
	}
	if e.ClusterLabel != "" {
		query += "," + e.ClusterLabel + "=" + strconv.Quote(w.Cluster)
	}
	query += "}"
	rows, err := e.Metrics.QueryLabels(ctx, query, e.Now)
	if err != nil {
		return result, "selector analysis; VictoriaMetrics: " + err.Error()
	}
	for i, c := range w.Containers {
		if !needsSource[i] {
			continue
		}
		seen, uncertain := false, false
		for _, row := range rows {
			if row["namespace"] != w.Namespace || row["pod"] != c.Pod || row["container"] != c.Name {
				continue
			}
			valid := row["__name__"] == a.semantic.Metric && (c.Reason == "" || row["reason"] == c.Reason)
			for key, value := range a.semantic.Labels {
				valid = valid && row[key] == value
			}
			if !valid {
				continue
			}
			if e.ClusterLabel != "" && row[e.ClusterLabel] != w.Cluster {
				continue
			}
			if evalSelector(m, row, true) != domain.Pass {
				continue
			}
			seen = true
			status, err := e.checkGates(ctx, w, gates, row)
			if err != nil {
				gateErr = err
			}
			uncertain = uncertain || status == domain.Unknown
			if status == domain.Pass {
				result[i] = domain.Pass
				break
			}
		}
		if seen && !uncertain && result[i] != domain.Pass {
			result[i] = domain.Fail
		}
	}
	if gateErr != nil {
		return result, "VictoriaMetrics: " + gateErr.Error()
	}
	return result, "static selectors and observed VictoriaMetrics labels; missing evidence is UNKNOWN"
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
	for _, a := range alerts {
		initial := make([]domain.Status, len(w.Containers))
		eligible := false
		for i, target := range w.Containers {
			initial[i] = staticScope(a, e.labels(w, target, a.semantic))
			eligible = eligible || initial[i] != domain.Fail
		}
		if !eligible {
			continue
		}
		perContainer, reason := e.scope(ctx, w, a, initial)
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
		s.Candidates = append(s.Candidates, domain.Candidate{Alert: a.alert.Name, Group: a.alert.Group, ID: a.alert.ID, Expression: a.alert.Query, ResolvedSelector: resolvedSelector, MatchMethod: a.method, RecordingRules: dependencies, Targets: targets, Checks: []domain.Check{
			{Type: domain.Exists, Status: a.exists, Reason: "loaded alert matched by " + a.method},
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
		for _, target := range w.Containers {
			missing.Targets = append(missing.Targets, domain.TargetFinding{Container: target, Scope: domain.Unknown})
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
