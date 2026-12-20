package engine

import (
	"fmt"
	"slices"
	"time"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

// Numeric conditions require the configured transformation and threshold.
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

func matchingJoin(b *metricsql.BinaryOpExpr, keys []string) bool {
	if b.GroupModifier.Op != "on" || len(keys) == 0 || len(b.GroupModifier.Args) != len(keys) || b.JoinModifier.Op != "" || b.FillLeft != nil || b.FillRight != nil {
		return false
	}
	for i, key := range keys {
		if !labelIdentifier.MatchString(key) || key == "__name__" || slices.Contains(keys[:i], key) || !slices.Contains(b.GroupModifier.Args, key) {
			return false
		}
	}
	return true
}

func joinTerms(expr metricsql.Expr, keys []string) []metricsql.Expr {
	if b, ok := expr.(*metricsql.BinaryOpExpr); ok && b.Op == "and" && matchingJoin(b, keys) {
		return append(joinTerms(b.Left, keys), joinTerms(b.Right, keys)...)
	}
	return []metricsql.Expr{expr}
}

func requireJoinKeys(result semanticAnalysis, keys []string) error {
	for _, key := range keys {
		if result.preservedLabels != nil && !result.preservedLabels[key] {
			return fmt.Errorf("aggregation dropped required label %s", key)
		}
	}
	return nil
}

func analyzeDependency(expr metricsql.Expr, signal domain.DependencySignal, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	sem := domain.SemanticSpec{Metric: signal.Metric, Mode: signal.Function, Window: signal.Window, MinWindow: signal.Window, Condition: signal.Condition, Labels: signal.Labels, HealthyLabels: map[string]string{}}
	if !containsSource(expr, sem, recordings, map[string]bool{}) {
		return semanticAnalysis{}, fmt.Errorf("dependency source missing")
	}
	result, err := analyzeCondition(expr, sem, recordings, stack)
	if err != nil {
		return result, err
	}
	// Require each configured identity label to be explicitly selected.
	for _, group := range result.selector.LabelFilterss {
		for key, value := range signal.Labels {
			found := false
			for _, filter := range group {
				if filter.Label == key && !filter.IsNegative && !filter.IsRegexp && filter.Value == value {
					found = true
				}
			}
			if !found {
				return semanticAnalysis{}, fmt.Errorf("dependency does not select %s=%q", key, value)
			}
		}
	}
	if len(result.labelGates)+len(result.podLabelGates) != 0 {
		return semanticAnalysis{}, fmt.Errorf("unsupported dependency label gate")
	}
	return result, nil
}

func mergeJoinFilters(result semanticAnalysis, aux *metricsql.MetricExpr, keys []string, labels map[string]string) (semanticAnalysis, error) {
	if len(aux.LabelFilterss) != 1 {
		return semanticAnalysis{}, fmt.Errorf("unsupported dependency selector")
	}
	selector := &metricsql.MetricExpr{}
	for _, group := range result.selector.LabelFilterss {
		filters := slices.Clone(group)
		for _, filter := range aux.LabelFilterss[0] {
			if filter.Label == "__name__" {
				continue
			}
			if value, ok := labels[filter.Label]; ok && !filter.IsNegative && !filter.IsRegexp && filter.Value == value && !slices.Contains(keys, filter.Label) {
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
