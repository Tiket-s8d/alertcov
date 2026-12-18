package engine

import (
	"fmt"
	"slices"

	"github.com/VictoriaMetrics/metricsql"
)

type vectorMatchingError struct {
	label string
	side  string
}

func (e *vectorMatchingError) Error() string {
	return fmt.Sprintf("and cannot match: %s operand always has a non-empty %q label, the other operand drops it", e.side, e.label)
}

// aggregationLabels describes labels that may or must appear after a grouping
// aggregation over a direct selector. Unknown expression shapes provide no proof.
func aggregationLabels(expr metricsql.Expr) (possible, required []string, ok bool) {
	if b, isComparison := expr.(*metricsql.BinaryOpExpr); isComparison {
		if !metricsql.IsBinaryOpCmp(b.Op) || b.GroupModifier.Op != "" || b.JoinModifier.Op != "" {
			return nil, nil, false
		}
		if _, scalar := b.Right.(*metricsql.NumberExpr); scalar {
			expr = b.Left
		} else if _, scalar := b.Left.(*metricsql.NumberExpr); scalar {
			expr = b.Right
		} else {
			return nil, nil, false
		}
	}
	agg, ok := expr.(*metricsql.AggrFuncExpr)
	if !ok || len(agg.Args) != 1 || agg.Limit != 0 ||
		(agg.Modifier.Op != "" && agg.Modifier.Op != "by") {
		return nil, nil, false
	}
	switch agg.Name {
	case "sum", "max", "min", "avg", "count", "group":
	default:
		return nil, nil, false
	}
	metric, ok := agg.Args[0].(*metricsql.MetricExpr)
	if !ok || len(metric.LabelFilterss) == 0 {
		return nil, nil, false
	}
	possible = agg.Modifier.Args
	for _, label := range possible {
		if label == "__name__" {
			continue
		}
		nonempty := true
		for _, group := range metric.LabelFilterss {
			excludesEmpty := false
			for _, filter := range group {
				if filter.Label == label && !matchesEmpty(filter) {
					excludesEmpty = true
				}
			}
			nonempty = nonempty && excludesEmpty
		}
		if nonempty {
			required = append(required, label)
		}
	}
	return possible, required, true
}

func matchesEmpty(filter metricsql.LabelFilter) bool {
	matched := filter.Value == ""
	if filter.IsRegexp {
		re, err := metricsql.CompileRegexpAnchored(filter.Value)
		if err != nil {
			return true
		}
		matched = re.MatchString("")
	}
	if filter.IsNegative {
		return !matched
	}
	return matched
}

func vectorMatchingConflict(b *metricsql.BinaryOpExpr) error {
	leftPossible, leftRequired, leftOK := aggregationLabels(b.Left)
	rightPossible, rightRequired, rightOK := aggregationLabels(b.Right)
	if !leftOK || !rightOK || b.JoinModifier.Op != "" || b.FillLeft != nil || b.FillRight != nil {
		return nil
	}
	matched := func(label string) bool {
		switch b.GroupModifier.Op {
		case "on":
			return slices.Contains(b.GroupModifier.Args, label)
		case "ignoring":
			return !slices.Contains(b.GroupModifier.Args, label)
		case "":
			return true
		default:
			return false
		}
	}
	for _, label := range leftRequired {
		if matched(label) && !slices.Contains(rightPossible, label) {
			return &vectorMatchingError{label: label, side: "left"}
		}
	}
	for _, label := range rightRequired {
		if matched(label) && !slices.Contains(leftPossible, label) {
			return &vectorMatchingError{label: label, side: "right"}
		}
	}
	return nil
}
