package engine

import (
	"fmt"
	"slices"
	"time"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

// Timed conditions require the matching transformation as well as the threshold.
// A lifetime restart count or a bare Unix timestamp cannot establish coverage.
func analyzeTimedMetric(operand metricsql.Expr, condition domain.Condition, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	if condition != semantic.Condition {
		return semanticAnalysis{}, fmt.Errorf("expected %s %g for %s", semantic.Condition.Operator, semantic.Condition.Value, semantic.Mode)
	}
	if agg, ok := operand.(*metricsql.AggrFuncExpr); ok && semantic.Mode == "increase" {
		if !supportedAggregation(agg) {
			return semanticAnalysis{}, fmt.Errorf("unsupported increase aggregation")
		}
		result, err := analyzeTimedMetric(agg.Args[0], condition, semantic, recordings, stack)
		if err != nil {
			return result, err
		}
		result.applyAggregation(agg)
		return result, nil
	}
	var source *metricsql.MetricExpr
	if semantic.Mode == "terminating" {
		source = ageSource(operand)
		if source == nil {
			return semanticAnalysis{}, fmt.Errorf("expected time() minus the deletion timestamp")
		}
	} else {
		fn, ok := operand.(*metricsql.FuncExpr)
		if !ok || fn.Name != "increase" || len(fn.Args) != 1 {
			return semanticAnalysis{}, fmt.Errorf("expected increase over %s", semantic.Window)
		}
		rollup, ok := fn.Args[0].(*metricsql.RollupExpr)
		window, err := time.ParseDuration(semantic.Window)
		if !ok || err != nil || window <= 0 || rollup.Window == nil || rollup.Window.Duration(0) != window.Milliseconds() ||
			rollup.Offset != nil || rollup.At != nil || rollup.ForSubquery() {
			return semanticAnalysis{}, fmt.Errorf("expected a fixed increase window of %s", semantic.Window)
		}
		source, _ = rollup.Expr.(*metricsql.MetricExpr)
		if source == nil {
			return semanticAnalysis{}, fmt.Errorf("expected a counter selector inside increase")
		}
	}
	if !isDirectSource(source, semantic.Metric) {
		return semanticAnalysis{}, fmt.Errorf("expected direct selector for %s", semantic.Metric)
	}
	return traceSelector(source, semantic, recordings, stack)
}

func ageSource(expr metricsql.Expr) *metricsql.MetricExpr {
	diff, ok := expr.(*metricsql.BinaryOpExpr)
	if !ok || diff.Op != "-" || diff.FillLeft != nil || diff.FillRight != nil {
		return nil
	}
	clock, ok := diff.Left.(*metricsql.FuncExpr)
	if !ok || clock.Name != "time" || len(clock.Args) != 0 {
		return nil
	}
	source, _ := diff.Right.(*metricsql.MetricExpr)
	return source
}

const terminationTimestamp = "kube_pod_container_status_last_terminated_timestamp"

func analyzeRecentOOM(b *metricsql.BinaryOpExpr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	keys := b.GroupModifier.Args
	if len(keys) != 3 || !slices.Contains(keys, "namespace") || !slices.Contains(keys, "pod") || !slices.Contains(keys, "container") ||
		b.JoinModifier.Op != "" || b.FillLeft != nil || b.FillRight != nil {
		return semanticAnalysis{}, fmt.Errorf("OOM timestamp must match on namespace, pod and container")
	}
	timing, ok := b.Right.(*metricsql.BinaryOpExpr)
	if !ok {
		return semanticAnalysis{}, fmt.Errorf("expected a recent termination age comparison")
	}
	operand, condition, err := comparison(timing)
	if err != nil {
		return semanticAnalysis{}, err
	}
	window, err := time.ParseDuration(semantic.Window)
	if err != nil || window <= 0 || condition.Operator != "<" || condition.Value != window.Seconds() {
		return semanticAnalysis{}, fmt.Errorf("expected a termination age below %s", semantic.Window)
	}
	ts := ageSource(operand)
	if ts == nil || !isDirectSource(ts, terminationTimestamp) || len(recordings[terminationTimestamp]) != 0 || len(ts.LabelFilterss) != 1 {
		return semanticAnalysis{}, fmt.Errorf("expected time() minus %s", terminationTimestamp)
	}
	// Last-terminated reason is a binary gauge. The matching timestamp is
	// independent, so only filters on the join keys can be pushed back.
	semantic.Mode = "binary"
	result, err := analyzeCondition(b.Left, semantic, recordings, stack)
	if err != nil {
		return result, err
	}
	if result.preservedLabels != nil && !result.preservedLabels["container"] {
		return semanticAnalysis{}, fmt.Errorf("OOM reason aggregation dropped container")
	}
	selector := &metricsql.MetricExpr{}
	for _, group := range result.selector.LabelFilterss {
		filters := slices.Clone(group)
		for _, filter := range ts.LabelFilterss[0] {
			if filter.Label == "__name__" {
				continue
			}
			if !slices.Contains(keys, filter.Label) {
				return semanticAnalysis{}, fmt.Errorf("unsupported timestamp filter on %s", filter.Label)
			}
			filters = append(filters, filter)
		}
		selector.LabelFilterss = append(selector.LabelFilterss, filters)
	}
	result.selector = selector
	return result, nil
}
