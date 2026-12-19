package engine

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

type labelGate struct {
	keys       []string
	metric     string
	selector   *metricsql.MetricExpr
	requireOne bool
}

var metricIdentifier = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
var labelIdentifier = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func parseLabelGate(keys []string, right metricsql.Expr, recordings recordingIndex) (labelGate, error) {
	gate := labelGate{keys: keys}
	for i, key := range keys {
		if !labelIdentifier.MatchString(key) || key == "__name__" || slices.Contains(keys[:i], key) {
			return gate, fmt.Errorf("unsupported matching key %q", key)
		}
	}
	if comparison, ok := right.(*metricsql.BinaryOpExpr); ok {
		num, scalar := comparison.Right.(*metricsql.NumberExpr)
		if comparison.Op != "==" || comparison.Bool || !scalar || num.N != 1 || comparison.GroupModifier.Op != "" || comparison.JoinModifier.Op != "" || comparison.FillLeft != nil || comparison.FillRight != nil {
			return gate, fmt.Errorf("expected a label selector or selector == 1")
		}
		gate.requireOne = true
		right = comparison.Left
	}
	selector, ok := right.(*metricsql.MetricExpr)
	if !ok || len(selector.LabelFilterss) == 0 {
		return gate, fmt.Errorf("expected a label selector after on")
	}
	gate.selector = selector
	gate.metric = exactMetricName(selector.LabelFilterss[0])
	if !metricIdentifier.MatchString(gate.metric) || !isDirectSource(selector, gate.metric) || len(recordings[gate.metric]) != 0 {
		return gate, fmt.Errorf("expected one direct label metric after on")
	}
	return gate, nil
}

func (g labelGate) hasKeys(labels map[string]string) bool {
	for _, key := range g.keys {
		if labels[key] == "" {
			return false
		}
	}
	return true
}

// Fetch the identity before applying the owner/team filters. An absent
// identity is inconclusive, while an observed different owner excludes it.
func (e Engine) checkGate(ctx context.Context, w domain.Workload, g labelGate, labels map[string]string) (domain.Status, error) {
	if e.Metrics == nil || !g.hasKeys(labels) {
		return domain.Unknown, nil
	}
	filters := make([]string, 0, len(g.keys))
	for _, key := range g.keys {
		filters = append(filters, key+"="+strconv.Quote(labels[key]))
	}
	query := g.metric + "{" + strings.Join(filters, ",") + "}"
	if g.requireOne {
		query += " == 1"
	}
	rows, err := e.Metrics.QueryLabels(ctx, query, e.Now)
	if err != nil {
		return domain.Unknown, err
	}
	seen, ambiguous := false, false
	for _, row := range rows {
		if row["__name__"] != g.metric || slices.ContainsFunc(g.keys, func(key string) bool { return row[key] != labels[key] }) {
			continue
		}
		same := e.ClusterLabel == "" || row[e.ClusterLabel] == w.Cluster
		if slices.Contains(g.keys, "pod") && row["namespace"] != w.Namespace {
			same = false
		}
		seen = seen || same
		match := evalSelector(g.selector, row, true)
		if same && match == domain.Pass {
			return domain.Pass, nil
		}
		ambiguous = ambiguous || match != domain.Fail
	}
	if seen && !ambiguous {
		return domain.Fail, nil
	}
	return domain.Unknown, nil
}

// Evaluate all dynamic joins on the same source series, so two different
// instances cannot jointly satisfy a chain of filters for one container.
func (e Engine) checkGates(ctx context.Context, w domain.Workload, gates []labelGate, labels map[string]string) (domain.Status, error) {
	status := domain.Pass
	var queryErr error
	for _, gate := range gates {
		match, err := e.checkGate(ctx, w, gate, labels)
		if err != nil {
			queryErr = err
		}
		if match == domain.Fail {
			return domain.Fail, queryErr
		}
		if match == domain.Unknown {
			status = domain.Unknown
		}
	}
	return status, queryErr
}
