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

func (g labelGate) queryKeys(labels map[string]string) string {
	filters := make([]string, 0, len(g.keys))
	for _, key := range g.keys {
		filters = append(filters, key+"="+strconv.Quote(labels[key]))
	}
	return strings.Join(filters, ",")
}

// Fetch the identity before applying owner/team filters so a missing
// series is distinguishable from an observed, excluded owner.
func (e Engine) checkGate(ctx context.Context, w domain.Workload, g labelGate, labels map[string]string) scopeResult {
	pod := w.Pods[labels["pod"]]
	for _, key := range g.keys {
		if labels[key] == "" {
			return g.unavailable(pod, fmt.Sprintf("source series missing join key %q", key), e.LabelMappings)
		}
	}
	if e.Metrics == nil {
		return g.unavailable(pod, "VictoriaMetrics unavailable", e.LabelMappings)
	}
	query := g.metric + "{" + g.queryKeys(labels) + "}"
	if g.requireOne {
		query += " == 1"
	}
	rows, err := e.Metrics.QueryLabels(ctx, query, e.Now)
	if err != nil {
		return g.unavailable(pod, "VictoriaMetrics: "+err.Error(), e.LabelMappings)
	}
	return e.matchGateRows(w, g, labels, rows)
}

func (e Engine) matchGateRows(w domain.Workload, g labelGate, labels map[string]string, rows []map[string]string) scopeResult {
	pod := w.Pods[labels["pod"]]
	identity := g.queryKeys(labels)
	var best scopeResult
	for _, row := range rows {
		if row["__name__"] != g.metric || slices.ContainsFunc(g.keys, func(key string) bool { return row[key] != labels[key] }) {
			continue
		}
		same := e.ClusterLabel == "" || row[e.ClusterLabel] == w.Cluster
		if slices.Contains(g.keys, "pod") {
			same = same && row["namespace"] == w.Namespace
		}
		if !same {
			if evalSelector(g.selector, row, true) != domain.Fail {
				best.alternative(g.unavailable(pod, identity+" matches another namespace or cluster", e.LabelMappings))
			}
			continue
		}
		if (g.metric == "node_labels" || g.metric == "kube_node_labels") && pod.NodeName != "" && row["node"] != "" && row["node"] != pod.NodeName {
			best.alternative(g.unavailable(pod, fmt.Sprintf("%s maps to node=%q, Pod scheduled on %q", identity, row["node"], pod.NodeName), e.LabelMappings))
			continue
		}
		if g.metric == "kube_pod_labels" && pod.UID != "" && row["uid"] != "" && row["uid"] != pod.UID {
			best.alternative(g.unavailable(pod, fmt.Sprintf("series uid=%q differs from current Pod uid=%q", row["uid"], pod.UID), e.LabelMappings))
			continue
		}
		candidate := scopeResult{status: domain.Pass}
		link := identity
		if slices.Contains(g.keys, "instance") && pod.HostIP != "" {
			link += fmt.Sprintf(", Pod hostIP=%q", pod.HostIP)
		}
		join := "and on(" + strings.Join(g.keys, ",") + ") " + g.metric
		if g.requireOne {
			join += " == 1"
		}
		candidate.add(domain.Pass, join, link)
		candidate.and(selectorResult(g.selector, row, true, pod, e.LabelMappings))
		if candidate.status == domain.Pass {
			return candidate
		}
		best.alternative(candidate)
	}
	if best.status == "" {
		return g.unavailable(pod, "no matching series for "+identity, e.LabelMappings)
	}
	return best
}

// All joins must succeed on a single source series.
func (e Engine) checkGates(ctx context.Context, w domain.Workload, gates []labelGate, labels map[string]string) scopeResult {
	result := scopeResult{status: domain.Pass}
	for _, gate := range gates {
		result.and(e.checkGate(ctx, w, gate, labels))
	}
	return result
}
