package engine

import (
	"fmt"
	"maps"
	"slices"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

type semanticAnalysis struct {
	selector        *metricsql.MetricExpr
	preservedLabels map[string]bool // nil means source labels are retained
	mayExceedOne    bool
	dependencies    []domain.Alert
	podLabelGates   []podLabelGate
}

type recordingIndex map[string][]domain.Alert

func indexRecordings(recordings []domain.Alert) recordingIndex {
	index := make(recordingIndex)
	for _, recording := range recordings {
		index[recording.Name] = append(index[recording.Name], recording)
	}
	return index
}

func sourceLabels(semantic domain.SemanticSpec) map[string]string {
	result := maps.Clone(semantic.Labels)
	if result == nil {
		result = map[string]string{}
	}
	result["__name__"] = semantic.Metric
	return result
}

func exactMetricName(group []metricsql.LabelFilter) string {
	for _, filter := range group {
		if filter.Label == "__name__" && !filter.IsNegative && !filter.IsRegexp {
			return filter.Value
		}
	}
	return ""
}

func containsSource(expr metricsql.Expr, semantic domain.SemanticSpec, recordings recordingIndex, visited map[string]bool) bool {
	found := false
	metricsql.VisitAll(expr, func(node metricsql.Expr) {
		m, ok := node.(*metricsql.MetricExpr)
		if !ok || found {
			return
		}
		for _, group := range m.LabelFilterss {
			name := exactMetricName(group)
			if name == semantic.Metric {
				found = evalFilters(group, sourceLabels(semantic), false) != domain.Fail
				if found {
					return
				}
			}
			if visited[name] {
				continue
			}
			visited[name] = true
			for _, r := range recordings[name] {
				if parsed, err := metricsql.Parse(r.Query); err == nil && containsSource(parsed, semantic, recordings, visited) {
					found = true
					return
				}
			}
		}
	})
	return found
}

// analyzeCondition proves that the comparison rejects zero and detects a single
// positive sample, accounting for whether upstream sums can exceed one.
func analyzeCondition(expr metricsql.Expr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	b, ok := expr.(*metricsql.BinaryOpExpr)
	if !ok || b.Bool {
		return semanticAnalysis{}, fmt.Errorf("unsupported alert condition")
	}
	if b.Op == "and" {
		return analyzePodLabelAnd(b, semantic, recordings, stack, true)
	}
	operand := b.Left
	operator := b.Op
	num, ok := b.Right.(*metricsql.NumberExpr)
	if !ok {
		num, ok = b.Left.(*metricsql.NumberExpr)
		operand = b.Right
		switch operator {
		case ">":
			operator = "<"
		case ">=":
			operator = "<="
		case "<":
			operator = ">"
		case "<=":
			operator = ">="
		}
	}
	if !ok {
		return semanticAnalysis{}, fmt.Errorf("unsupported non-scalar comparison")
	}
	condition := domain.Condition{Operator: operator, Value: num.N}
	if condition.Matches(0) != semantic.Condition.Matches(0) || condition.Matches(1) != semantic.Condition.Matches(1) {
		return semanticAnalysis{}, fmt.Errorf("comparison does not detect the configured failure state")
	}
	result, err := traceMetric(operand, semantic, recordings, stack)
	if err != nil {
		return result, err
	}
	if result.mayExceedOne && operator != ">" && operator != ">=" && !(operator == "!=" && num.N == 0) {
		return semanticAnalysis{}, fmt.Errorf("comparison may miss aggregated positive values")
	}
	return result, nil
}

func traceMetric(expr metricsql.Expr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	switch node := expr.(type) {
	case *metricsql.MetricExpr:
		return traceSelector(node, semantic, recordings, stack)
	case *metricsql.AggrFuncExpr:
		if (node.Name != "max" && node.Name != "sum") || len(node.Args) != 1 || node.Limit != 0 ||
			node.Modifier.Op != "by" || !slices.Contains(node.Modifier.Args, "namespace") || !slices.Contains(node.Modifier.Args, "pod") {
			return semanticAnalysis{}, fmt.Errorf("unsupported aggregation")
		}
		result, err := traceMetric(node.Args[0], semantic, recordings, stack)
		if err != nil {
			return result, err
		}
		retained := map[string]bool{}
		for _, label := range node.Modifier.Args {
			if result.preservedLabels == nil || result.preservedLabels[label] {
				retained[label] = true
			}
		}
		result.preservedLabels = retained
		result.mayExceedOne = result.mayExceedOne || node.Name == "sum"
		return result, nil
	case *metricsql.FuncExpr:
		if node.Name != "max_over_time" || len(node.Args) != 1 {
			return semanticAnalysis{}, fmt.Errorf("unsupported function %s", node.Name)
		}
		rollup, ok := node.Args[0].(*metricsql.RollupExpr)
		if !ok || rollup.Window == nil || rollup.Offset != nil || rollup.At != nil || rollup.ForSubquery() {
			return semanticAnalysis{}, fmt.Errorf("unsupported rollup")
		}
		return traceMetric(rollup.Expr, semantic, recordings, stack)
	case *metricsql.BinaryOpExpr:
		if node.Op == "and" {
			return analyzePodLabelAnd(node, semantic, recordings, stack, false)
		}
		return analyzeCondition(node, semantic, recordings, stack)
	default:
		return semanticAnalysis{}, fmt.Errorf("unsupported metric transformation")
	}
}

func traceSelector(node *metricsql.MetricExpr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	isSource := len(node.LabelFilterss) > 0
	for _, group := range node.LabelFilterss {
		isSource = isSource && exactMetricName(group) == semantic.Metric
	}
	if isSource {
		if len(recordings[semantic.Metric]) > 0 {
			return semanticAnalysis{}, fmt.Errorf("source metric %s also has a loaded recording rule", semantic.Metric)
		}
		return semanticAnalysis{selector: node}, nil
	}
	if len(node.LabelFilterss) != 1 {
		return semanticAnalysis{}, fmt.Errorf("unsupported recording selector")
	}
	group := node.LabelFilterss[0]
	name := exactMetricName(group)
	if name == "" {
		return semanticAnalysis{}, fmt.Errorf("unsupported metric selector")
	}
	for _, filter := range group {
		if filter.Label == "__name__" && evalFilters([]metricsql.LabelFilter{filter}, map[string]string{"__name__": name}, true) != domain.Pass {
			return semanticAnalysis{}, fmt.Errorf("recording metric %s is excluded by its selector", name)
		}
	}
	if stack[name] {
		return semanticAnalysis{}, fmt.Errorf("recording rule cycle at %s", name)
	}
	rules := recordings[name]
	if len(rules) != 1 {
		return semanticAnalysis{}, fmt.Errorf("recording rule %s has %d loaded definitions", name, len(rules))
	}
	r := rules[0]
	if (r.DatasourceType != "" && r.DatasourceType != "prometheus") || len(r.Labels) > 0 {
		return semanticAnalysis{}, fmt.Errorf("recording rule %s has unsupported datasource or label overrides", name)
	}
	expr, err := metricsql.Parse(r.Query)
	if err != nil {
		return semanticAnalysis{}, fmt.Errorf("recording rule %s: %w", name, err)
	}
	stack[name] = true
	result, err := traceMetric(expr, semantic, recordings, stack)
	delete(stack, name)
	if err != nil {
		return result, fmt.Errorf("recording rule %s: %w", name, err)
	}
	// Filters on a recording series can be sent back to the source only if the
	// corresponding labels survive every upstream transformation.
	selector := &metricsql.MetricExpr{}
	for _, rawGroup := range result.selector.LabelFilterss {
		filters := slices.Clone(rawGroup)
		for _, filter := range group {
			if filter.Label == "__name__" {
				continue
			}
			if result.preservedLabels != nil && !result.preservedLabels[filter.Label] {
				return semanticAnalysis{}, fmt.Errorf("recording rule %s does not preserve selector label %s", name, filter.Label)
			}
			filters = append(filters, filter)
		}
		selector.LabelFilterss = append(selector.LabelFilterss, filters)
	}
	result.selector = selector
	result.dependencies = append(result.dependencies, r)
	return result, nil
}
