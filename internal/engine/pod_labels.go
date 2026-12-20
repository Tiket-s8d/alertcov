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

func analyzeLabelAnd(b *metricsql.BinaryOpExpr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool, requireCondition bool) (semanticAnalysis, error) {
	if err := vectorMatchingConflict(b); err != nil {
		return semanticAnalysis{}, err
	}
	keys := b.GroupModifier.Args
	if b.GroupModifier.Op != "on" || len(keys) == 0 ||
		b.JoinModifier.Op != "" || b.FillLeft != nil || b.FillRight != nil {
		return semanticAnalysis{}, fmt.Errorf("unsupported conditional vector matching with and")
	}
	gate, err := parseLabelGate(keys, b.Right, recordings)
	if err != nil {
		return semanticAnalysis{}, err
	}
	var result semanticAnalysis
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
	// Keep the batched query for the common kube-state-metrics filter.
	if domain.LabelMetricFor(gate.metric).Batch && gate.requireOne && slices.Contains(keys, "pod") &&
		(len(keys) == 1 || len(keys) == 2 && slices.Contains(keys, "namespace")) {
		result.podLabelGates = append(result.podLabelGates, gate)
	} else {
		result.labelGates = append(result.labelGates, gate)
	}
	return result, nil
}

func (e Engine) applyPodLabelGate(ctx context.Context, w domain.Workload, gate labelGate, result []scopeResult) {
	var pods []string
	for i, c := range w.Containers {
		if result[i].status != domain.Fail {
			pods = append(pods, c.Pod)
		}
	}
	sort.Strings(pods)
	pods = slices.Compact(pods)
	matching := make(map[string]scopeResult, len(pods))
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
		pattern := strings.Join(patterns, "|")
		batch := pods[:len(patterns)]
		pods = pods[len(patterns):]
		query := gate.metric + "{pod=~" + strconv.Quote(pattern)
		if slices.Contains(gate.keys, "namespace") {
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
		for _, pod := range batch {
			if err != nil {
				matching[pod] = gate.unavailable(w.Pods[pod], "VictoriaMetrics: "+err.Error(), e.LabelMappings)
				continue
			}
			identity := map[string]string{"namespace": w.Namespace, "pod": pod}
			matching[pod] = e.matchGateRows(w, gate, identity, rows)
		}
	}
	for i, c := range w.Containers {
		if result[i].status != domain.Fail {
			result[i].and(matching[c.Pod])
		}
	}
}
