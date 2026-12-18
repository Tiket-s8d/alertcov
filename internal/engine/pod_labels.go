package engine

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

type podLabelGate struct {
	selector       *metricsql.MetricExpr
	matchNamespace bool
}

func analyzePodLabelAnd(b *metricsql.BinaryOpExpr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool, requireCondition bool) (semanticAnalysis, error) {
	if err := vectorMatchingConflict(b); err != nil {
		return semanticAnalysis{}, err
	}
	keys := b.GroupModifier.Args
	if b.GroupModifier.Op != "on" || !slices.Contains(keys, "pod") ||
		(len(keys) != 1 && !(len(keys) == 2 && slices.Contains(keys, "namespace"))) ||
		b.JoinModifier.Op != "" || b.FillLeft != nil || b.FillRight != nil {
		return semanticAnalysis{}, fmt.Errorf("unsupported conditional vector matching with and")
	}
	right, ok := b.Right.(*metricsql.BinaryOpExpr)
	if !ok || right.Op != "==" || right.Bool || right.GroupModifier.Op != "" || right.JoinModifier.Op != "" || right.FillLeft != nil || right.FillRight != nil {
		return semanticAnalysis{}, fmt.Errorf("unsupported pod-label condition")
	}
	num, ok := right.Right.(*metricsql.NumberExpr)
	selector, metricOK := right.Left.(*metricsql.MetricExpr)
	if !ok || num.N != 1 || !metricOK || len(selector.LabelFilterss) == 0 || len(recordings["kube_pod_labels"]) > 0 {
		return semanticAnalysis{}, fmt.Errorf("unsupported pod-label condition")
	}
	for _, group := range selector.LabelFilterss {
		if exactMetricName(group) != "kube_pod_labels" {
			return semanticAnalysis{}, fmt.Errorf("unsupported right-hand metric for pod-label matching")
		}
	}
	var result semanticAnalysis
	var err error
	if requireCondition {
		result, err = analyzeCondition(b.Left, semantic, recordings, stack)
	} else {
		result, err = traceMetric(b.Left, semantic, recordings, stack)
	}
	if err != nil {
		return result, err
	}
	for _, key := range keys {
		if result.preservedLabels != nil && !result.preservedLabels[key] {
			return semanticAnalysis{}, fmt.Errorf("left operand does not retain matching label %s", key)
		}
	}
	result.podLabelGates = append(result.podLabelGates, podLabelGate{selector: selector, matchNamespace: slices.Contains(keys, "namespace")})
	return result, nil
}

// PreparePodBatches shares bounded queries across workloads in a namespace.
// Build the index once before starting workers. Only matching gates issue reads.
func (e *Engine) PreparePodBatches(workloads []domain.Workload) {
	names := map[string][]string{}
	for _, w := range workloads {
		for _, c := range w.Containers {
			names[w.Namespace] = append(names[w.Namespace], c.Pod)
		}
		names[w.Namespace] = append(names[w.Namespace], w.FailedPods...)
		names[w.Namespace] = append(names[w.Namespace], w.DeletingPods...)
	}
	e.podBatches = make(map[string]string)
	for ns, pods := range names {
		sort.Strings(pods)
		pods = slices.Compact(pods)
		for len(pods) > 0 {
			size := 0
			var patterns []string
			for _, pod := range pods {
				if size >= 3000 || len(patterns) >= 64 {
					break
				}
				pattern := regexp.QuoteMeta(pod)
				size += len(pattern) + 1
				patterns = append(patterns, pattern)
			}
			batch := strings.Join(patterns, "|")
			for _, pod := range pods[:len(patterns)] {
				e.podBatches[ns+"/"+pod] = batch
			}
			pods = pods[len(patterns):]
		}
	}
}

func (e Engine) applyPodLabelGate(ctx context.Context, w domain.Workload, gate podLabelGate, result []domain.Status) string {
	pods := map[string]bool{}
	for i, c := range w.Containers {
		if result[i] != domain.Fail {
			pods[c.Pod] = true
		}
	}
	if len(pods) == 0 {
		return "pod-label matching: no eligible pods"
	}
	batches := map[string][]string{}
	for pod := range pods {
		pattern := e.podBatches[w.Namespace+"/"+pod]
		if pattern == "" {
			pattern = regexp.QuoteMeta(pod)
		}
		batches[pattern] = append(batches[pattern], pod)
	}
	matching := make(map[string]domain.Status, len(pods))
	counts := map[domain.Status]int{}
	var queryErr error
	for pattern, batch := range batches {
		query := "kube_pod_labels{pod=~" + strconv.Quote(pattern)
		if gate.matchNamespace {
			query += ",namespace=" + strconv.Quote(w.Namespace)
		}
		query += "} == 1"
		var rows []map[string]string
		var err error
		if e.Metrics == nil {
			err = fmt.Errorf("VictoriaMetrics unavailable")
		} else {
			rows, err = e.Metrics.QueryLabels(ctx, query, e.Now)
		}
		if err != nil {
			queryErr = err
		}
		for _, pod := range batch {
			status := domain.Unknown
			if err == nil {
				status = e.podLabelStatus(w, pod, gate, rows)
			}
			matching[pod] = status
			counts[status]++
		}
	}
	for i, c := range w.Containers {
		if result[i] == domain.Fail {
			continue
		}
		switch matching[c.Pod] {
		case domain.Fail:
			result[i] = domain.Fail
		case domain.Unknown:
			result[i] = domain.Unknown
		}
	}
	reason := fmt.Sprintf("pod-label matching %s (%d pods matched, %d excluded, %d unconfirmed)",
		gate.selector.AppendString(nil), counts[domain.Pass], counts[domain.Fail], counts[domain.Unknown])
	if queryErr != nil {
		reason += "; " + queryErr.Error()
	}
	return reason
}

func (e Engine) podLabelStatus(w domain.Workload, pod string, gate podLabelGate, rows []map[string]string) domain.Status {
	seenIdentity := false
	ambiguous := false
	for _, row := range rows {
		if row["pod"] != pod || (gate.matchNamespace && row["namespace"] != w.Namespace) {
			continue
		}
		if row["__name__"] != "kube_pod_labels" {
			continue
		}
		sameIdentity := row["namespace"] == w.Namespace && (e.ClusterLabel == "" || row[e.ClusterLabel] == w.Cluster)
		if sameIdentity {
			seenIdentity = true
		}
		match := evalSelector(gate.selector, row, true)
		if match == domain.Pass {
			if sameIdentity {
				return domain.Pass
			}
			ambiguous = true
		} else if match == domain.Unknown {
			ambiguous = true
		}
	}
	if seenIdentity && !ambiguous {
		return domain.Fail
	}
	return domain.Unknown
}
