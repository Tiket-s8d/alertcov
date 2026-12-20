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
func analyzeNumericMetric(operand metricsql.Expr, condition domain.Condition, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	if condition != semantic.Condition {
		return semanticAnalysis{}, fmt.Errorf("comparison %s %g does not match %s %g for %s", condition.Operator, condition.Value, semantic.Condition.Operator, semantic.Condition.Value, semantic.Mode)
	}
	if semantic.Mode != "age" {
		// Follow aggregations and recording rules to the configured source.
		return traceMetric(operand, semantic, recordings, stack)
	}
	source := ageSource(operand)
	if source == nil || !isDirectSource(source, semantic.Metric) {
		return semanticAnalysis{}, fmt.Errorf("expected time() minus %s", semantic.Metric)
	}
	return traceSelector(source, semantic, recordings, stack)
}

func traceRangeFunction(fn *metricsql.FuncExpr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	if fn.Name != semantic.Mode || len(fn.Args) != 1 {
		return semanticAnalysis{}, fmt.Errorf("found %s, expected %s over %s", fn.Name, semantic.Mode, semantic.WindowDescription())
	}
	rollup, ok := fn.Args[0].(*metricsql.RollupExpr)
	if !ok || rollup.Window == nil || rollup.Offset != nil || rollup.At != nil || rollup.ForSubquery() {
		return semanticAnalysis{}, fmt.Errorf("%s: expected fixed window without offset, @ or subquery", fn.AppendString(nil))
	}
	maximum, err := time.ParseDuration(semantic.Window)
	minimum := maximum
	if err == nil && semantic.MinWindow != "" {
		minimum, err = time.ParseDuration(semantic.MinWindow)
	}
	ms := rollup.Window.Duration(0)
	if err != nil || minimum <= 0 || ms < minimum.Milliseconds() || ms > maximum.Milliseconds() {
		return semanticAnalysis{}, fmt.Errorf("%s: expected window %s", fn.AppendString(nil), semantic.WindowDescription())
	}
	source, ok := rollup.Expr.(*metricsql.MetricExpr)
	if !ok || !isDirectSource(source, semantic.Metric) {
		return semanticAnalysis{}, fmt.Errorf("expected direct selector for %s inside %s", semantic.Metric, semantic.Mode)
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

func analyzeTimestampJoin(b *metricsql.BinaryOpExpr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	req := semantic.Requires
	keys := b.GroupModifier.Args
	if b.GroupModifier.Op != "on" || len(keys) != len(req.On) || slices.ContainsFunc(req.On, func(key string) bool { return !slices.Contains(keys, key) }) ||
		b.JoinModifier.Op != "" || b.FillLeft != nil || b.FillRight != nil {
		return semanticAnalysis{}, fmt.Errorf("%s must match on %v", req.Metric, req.On)
	}
	timing, ok := b.Right.(*metricsql.BinaryOpExpr)
	if !ok {
		return semanticAnalysis{}, fmt.Errorf("expected an age comparison for %s", req.Metric)
	}
	operand, condition, err := comparison(timing)
	if err != nil {
		return semanticAnalysis{}, err
	}
	window, err := time.ParseDuration(req.MaxAge)
	if err != nil || window <= 0 || condition.Operator != "<" || condition.Value != window.Seconds() {
		return semanticAnalysis{}, fmt.Errorf("expected age below %s", req.MaxAge)
	}
	ts := ageSource(operand)
	if ts == nil || !isDirectSource(ts, req.Metric) || len(recordings[req.Metric]) != 0 || len(ts.LabelFilterss) != 1 {
		return semanticAnalysis{}, fmt.Errorf("expected time() minus %s", req.Metric)
	}
	semantic.Requires = nil
	result, err := analyzeCondition(b.Left, semantic, recordings, stack)
	if err != nil {
		return result, err
	}
	for _, key := range keys {
		if result.preservedLabels != nil && !result.preservedLabels[key] {
			return semanticAnalysis{}, fmt.Errorf("aggregation dropped timestamp join key %s", key)
		}
	}
	return mergeJoinFilters(result, ts, keys)
}

// A recent counter increment and the failure state must refer to the same
// target. Both operands may aggregate as long as the join keys survive.
func analyzeCounterJoin(b, counter *metricsql.BinaryOpExpr, sem domain.SemanticSpec, rec recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	req := sem.Requires
	keys := b.GroupModifier.Args
	if b.GroupModifier.Op != "on" || len(keys) != len(req.On) || slices.ContainsFunc(req.On, func(k string) bool { return !slices.Contains(keys, k) }) || b.JoinModifier.Op != "" || b.FillLeft != nil || b.FillRight != nil {
		return semanticAnalysis{}, fmt.Errorf("counter must match on %v", req.On)
	}
	state := b.Left
	if counter == b.Left {
		state = b.Right
	}
	sem.Requires = nil
	result, err := analyzeCondition(state, sem, rec, stack)
	if err != nil {
		return result, err
	}
	_, cmp, err := comparison(counter)
	if err != nil || !(cmp.Operator == ">" && cmp.Value == 0 || cmp.Operator == ">=" && cmp.Value == 1) {
		return semanticAnalysis{}, fmt.Errorf("expected a positive counter increase")
	}
	delta, err := analyzeCondition(counter, domain.SemanticSpec{Metric: req.AlternativeCounter, Mode: "increase", Window: req.MaxAge, Condition: cmp}, rec, stack)
	if err != nil {
		return delta, err
	}
	if len(delta.selector.LabelFilterss) != 1 || len(delta.labelGates)+len(delta.podLabelGates) > 0 {
		return semanticAnalysis{}, fmt.Errorf("unsupported counter selector or nested join")
	}
	for _, k := range keys {
		if result.preservedLabels != nil && !result.preservedLabels[k] || delta.preservedLabels != nil && !delta.preservedLabels[k] {
			return semanticAnalysis{}, fmt.Errorf("aggregation dropped counter join key %s", k)
		}
	}
	if counter == b.Left {
		result.preservedLabels = delta.preservedLabels
	}
	result.dependencies = append(result.dependencies, delta.dependencies...)
	result.counterJoin = true
	return mergeJoinFilters(result, delta.selector, keys)
}

func mergeJoinFilters(result semanticAnalysis, aux *metricsql.MetricExpr, keys []string) (semanticAnalysis, error) {
	selector := &metricsql.MetricExpr{}
	for _, group := range result.selector.LabelFilterss {
		filters := slices.Clone(group)
		for _, filter := range aux.LabelFilterss[0] {
			if filter.Label == "__name__" {
				continue
			}
			if !slices.Contains(keys, filter.Label) {
				return semanticAnalysis{}, fmt.Errorf("unsupported auxiliary filter on %s", filter.Label)
			}
			if !slices.Contains(filters, filter) {
				filters = append(filters, filter)
			}
		}
		selector.LabelFilterss = append(selector.LabelFilterss, filters)
	}
	result.selector = selector
	return result, nil
}
