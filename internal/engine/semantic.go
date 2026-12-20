package engine

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

type semanticAnalysis struct {
	matchedSignals  []domain.DependencySignal
	selector        *metricsql.MetricExpr
	preservedLabels map[string]bool // nil means source labels are retained
	mayExceedOne    bool
	dependencies    []domain.Alert
	podLabelGates   []labelGate
	labelGates      []labelGate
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
		if filter.Label != "__name__" || filter.IsNegative {
			continue
		}
		if !filter.IsRegexp {
			return filter.Value
		}
		// An anchored literal is as precise as an equality matcher. A pattern
		// which could include other, non-binary metrics needs separate evidence.
		pattern := strings.TrimPrefix(strings.TrimSuffix(filter.Value, "$"), "^")
		if re, err := regexp.Compile(pattern); err == nil {
			if literal, complete := re.LiteralPrefix(); complete {
				return literal
			}
		}
	}
	return ""
}

func possibleSource(group []metricsql.LabelFilter, semantic domain.SemanticSpec) bool {
	for _, filter := range group {
		if filter.Label == "__name__" && !filter.IsNegative {
			labels := sourceLabels(semantic)
			if len(semantic.Alternatives) == 0 {
				return evalFilters(group, labels, false) != domain.Fail
			}
			for _, reason := range semantic.Alternatives {
				labels["reason"] = reason
				if evalFilters(group, labels, false) != domain.Fail {
					return true
				}
			}
			return false
		}
	}
	return false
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
			if possibleSource(group, semantic) {
				found = true
				return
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

func analyzeCondition(expr metricsql.Expr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	if semantic.Mode == "behavior" {
		return semanticAnalysis{}, fmt.Errorf("no static condition configured, use --mode behavioral")
	}
	semantic = legacyDefaults(semantic)
	b, ok := expr.(*metricsql.BinaryOpExpr)
	if !ok || b.Bool {
		return semanticAnalysis{}, fmt.Errorf("unsupported alert condition")
	}
	if b.Op == "and" {
		// With the same match keys we can regroup set intersections. Keep
		// the first term on the left because it supplies the result labels.
		keys := b.GroupModifier.Args
		sameJoin := func(e metricsql.Expr) bool {
			child, ok := e.(*metricsql.BinaryOpExpr)
			return ok && child.Op == "and" && matchingJoin(child, keys)
		}
		if matchingJoin(b, keys) && (sameJoin(b.Right) || (sameJoin(b.Left) && !containsSource(b.Left, semantic, recordings, map[string]bool{}))) {
			terms := joinTerms(b, keys)
			for i, primary := range terms {
				if !containsSource(primary, semantic, recordings, map[string]bool{}) {
					continue
				}
				joined := terms[0]
				if i != 0 {
					node := *b
					node.Left, node.Right = joined, primary
					joined = &node
				}
				for j := 1; j < len(terms); j++ {
					if i == j {
						continue
					}
					node := *b
					node.Left, node.Right = joined, terms[j]
					joined = &node
				}
				if result, err := analyzeCondition(joined, semantic, recordings, stack); err == nil {
					return result, nil
				}
			}
			return semanticAnalysis{}, fmt.Errorf("unsupported grouped dependency join")
		}
		for i, dep := range semantic.Dependencies {
			for _, signal := range dep.AnyOf {
				if !matchingJoin(b, dep.On) {
					continue
				}
				for _, sides := range [][2]metricsql.Expr{{b.Left, b.Right}, {b.Right, b.Left}} {
					aux, err := analyzeDependency(sides[1], signal, recordings, stack)
					if err != nil {
						continue
					}
					remaining := semantic
					remaining.Dependencies = slices.Delete(slices.Clone(semantic.Dependencies), i, i+1)
					result, err := analyzeCondition(sides[0], remaining, recordings, stack)
					if err != nil {
						continue
					}
					if err := requireJoinKeys(result, dep.On); err != nil {
						return semanticAnalysis{}, err
					}
					if err := requireJoinKeys(aux, dep.On); err != nil {
						return semanticAnalysis{}, err
					}
					result, err = mergeJoinFilters(result, aux.selector, dep.On, signal.Labels)
					if err != nil {
						return result, err
					}
					// PromQL "and" preserves the labels of its left operand.
					if sides[1] == b.Left {
						result.preservedLabels = aux.preservedLabels
					}
					result.dependencies = append(result.dependencies, aux.dependencies...)
					result.matchedSignals = append(result.matchedSignals, signal)
					return result, nil
				}
			}
		}
		return analyzeLabelAnd(b, semantic, recordings, stack, true)
	}
	operand, condition, err := comparison(b)
	if err != nil {
		return semanticAnalysis{}, err
	}
	if len(semantic.Dependencies) != 0 {
		return semanticAnalysis{}, fmt.Errorf("missing required dependency join")
	}
	if semantic.Mode != "" && semantic.Mode != "binary" {
		result, err := analyzeNumericMetric(operand, condition, semantic, recordings, stack)
		if err == nil && includesHealthyState(result.selector, semantic) {
			return semanticAnalysis{}, fmt.Errorf("selector also includes the configured healthy state")
		}
		return result, err
	}
	if condition.Matches(0) != semantic.Condition.Matches(0) || condition.Matches(1) != semantic.Condition.Matches(1) {
		return semanticAnalysis{}, fmt.Errorf("comparison %s %g must detect 1 and reject 0", condition.Operator, condition.Value)
	}
	result, err := traceMetric(operand, semantic, recordings, stack)
	if err != nil {
		return result, err
	}
	if includesHealthyState(result.selector, semantic) {
		return semanticAnalysis{}, fmt.Errorf("selector also includes the configured healthy state")
	}
	if result.mayExceedOne && condition.Operator != ">" && condition.Operator != ">=" && !(condition.Operator == "!=" && condition.Value == 0) {
		return semanticAnalysis{}, fmt.Errorf("comparison may miss aggregated positive values")
	}
	return result, nil
}

// Phase and readiness emit a series for each possible value. Testing the
// entire family for >0 would select healthy pods as well as failed ones.
func includesHealthyState(selector *metricsql.MetricExpr, semantic domain.SemanticSpec) bool {
	if len(semantic.HealthyLabels) == 0 {
		return false
	}
	healthy := sourceLabels(semantic)
	maps.Copy(healthy, semantic.HealthyLabels)
	for _, group := range selector.LabelFilterss {
		if possibleSource(group, semantic) && evalFilters(group, healthy, false) != domain.Fail {
			return true
		}
	}
	return false
}

func comparison(b *metricsql.BinaryOpExpr) (metricsql.Expr, domain.Condition, error) {
	if b.Bool || !metricsql.IsBinaryOpCmp(b.Op) || b.FillLeft != nil || b.FillRight != nil {
		return nil, domain.Condition{}, fmt.Errorf("unsupported comparison")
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
		return nil, domain.Condition{}, fmt.Errorf("unsupported non-scalar comparison")
	}
	return operand, domain.Condition{Operator: operator, Value: num.N}, nil
}

func supportedAggregation(node *metricsql.AggrFuncExpr) bool {
	return (node.Name == "max" || node.Name == "sum") && len(node.Args) == 1 && node.Limit == 0 &&
		node.Modifier.Op == "by"
}

func (result *semanticAnalysis) applyAggregation(node *metricsql.AggrFuncExpr) {
	retained := map[string]bool{}
	for _, label := range node.Modifier.Args {
		if result.preservedLabels == nil || result.preservedLabels[label] {
			retained[label] = true
		}
	}
	result.preservedLabels = retained
	result.mayExceedOne = result.mayExceedOne || node.Name == "sum"
}

func traceMetric(expr metricsql.Expr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	rangeFunction := semantic.Window != ""
	switch node := expr.(type) {
	case *metricsql.MetricExpr:
		if rangeFunction && isDirectSource(node, semantic.Metric) {
			return semanticAnalysis{}, fmt.Errorf("raw metric requires %s over %s", semantic.Mode, semantic.WindowDescription())
		}
		return traceSelector(node, semantic, recordings, stack)
	case *metricsql.AggrFuncExpr:
		if !supportedAggregation(node) {
			return semanticAnalysis{}, fmt.Errorf("unsupported aggregation")
		}
		result, err := traceMetric(node.Args[0], semantic, recordings, stack)
		if err != nil {
			return result, err
		}
		result.applyAggregation(node)
		return result, nil
	case *metricsql.FuncExpr:
		if rangeFunction {
			return traceRangeFunction(node, semantic, recordings, stack)
		}
		if semantic.Mode == "raw" || node.Name != "max_over_time" || len(node.Args) != 1 {
			return semanticAnalysis{}, fmt.Errorf("unsupported function %s", node.Name)
		}
		rollup, ok := node.Args[0].(*metricsql.RollupExpr)
		if !ok || rollup.Window == nil || rollup.Offset != nil || rollup.At != nil || rollup.ForSubquery() {
			return semanticAnalysis{}, fmt.Errorf("unsupported rollup")
		}
		return traceMetric(rollup.Expr, semantic, recordings, stack)
	case *metricsql.BinaryOpExpr:
		if node.Op == "and" {
			return analyzeLabelAnd(node, semantic, recordings, stack, false)
		}
		if rangeFunction || semantic.Mode == "raw" {
			return semanticAnalysis{}, fmt.Errorf("unsupported transformation of numeric signal")
		}
		return analyzeCondition(node, semantic, recordings, stack)
	default:
		return semanticAnalysis{}, fmt.Errorf("unsupported metric transformation")
	}
}

func isDirectSource(node *metricsql.MetricExpr, name string) bool {
	for _, group := range node.LabelFilterss {
		if exactMetricName(group) != name {
			return false
		}
		for _, filter := range group {
			if filter.Label == "__name__" && evalFilters([]metricsql.LabelFilter{filter}, map[string]string{"__name__": name}, true) != domain.Pass {
				return false
			}
		}
	}
	return len(node.LabelFilterss) > 0
}

func traceSelector(node *metricsql.MetricExpr, semantic domain.SemanticSpec, recordings recordingIndex, stack map[string]bool) (semanticAnalysis, error) {
	if isDirectSource(node, semantic.Metric) {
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
