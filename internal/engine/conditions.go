package engine

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
)

type scopeResult struct {
	status domain.Status
	checks []domain.ConditionFinding
}

func (r *scopeResult) add(status domain.Status, condition, reason string) {
	r.checks = append(r.checks, domain.ConditionFinding{Status: status, Condition: condition, Reason: reason})
}

func (r *scopeResult) and(other scopeResult) {
	r.checks = append(r.checks, other.checks...)
	if other.status == domain.Fail || r.status == domain.Pass {
		r.status = other.status
	}
}

// A selector or join can have multiple matching series. A single confirmed
// match suffices. Without one, incomplete evidence takes priority over FAIL.
func (r *scopeResult) alternative(other scopeResult) {
	if r.status == "" || other.status == domain.Pass || (r.status == domain.Fail && other.status == domain.Unknown) {
		*r = other
	} else if r.status == other.status && r.status != domain.Pass {
		r.checks = append(r.checks, other.checks...)
	}
}

func unknown(condition, reason string) scopeResult {
	r := scopeResult{status: domain.Unknown}
	r.add(domain.Unknown, condition, reason)
	return r
}

var labelPunctuation = regexp.MustCompile(`[^a-zA-Z0-9_]`)

// Kubernetes metadata is independent evidence. Never use it to fill in an
// absent label on a PromQL series or to change a join key.
func objectLabel(pod domain.PodContext, metric, key string, mappings []domain.LabelMapping) (string, string, bool) {
	for _, m := range mappings {
		if m.Metric != metric || m.Label != key {
			continue
		}
		if m.Source == "pod" {
			v, ok := pod.Labels[m.Key]
			return "Pod " + m.Key, v, ok
		}
		if m.Source == "node" {
			v, ok := pod.NodeLabels[m.Key]
			return "Node " + m.Key, v, ok
		}
		return "", "", false
	}
	var labels map[string]string
	var kind string
	switch metric {
	case "kube_pod_labels", "pod_labels":
		kind, labels = "Pod", pod.Labels
	case "kube_node_labels", "node_labels":
		kind, labels = "Node", pod.NodeLabels
	default:
		return "", "", false
	}
	if strings.HasPrefix(key, "label_") {
		var name string
		for k := range labels {
			if "label_"+labelPunctuation.ReplaceAllString(k, "_") == key {
				if name != "" {
					return "", "", false
				}
				name = k
			}
		}
		if name != "" {
			return kind + " " + name, labels[name], true
		}
	}
	if !strings.HasPrefix(metric, "kube_") {
		v, ok := labels[key]
		return kind + " " + key, v, ok
	}
	return "", "", false
}

func selectorResult(selector *metricsql.MetricExpr, labels map[string]string, complete bool, pod domain.PodContext, mappings []domain.LabelMapping) scopeResult {
	var best scopeResult
	for _, group := range selector.LabelFilterss {
		candidate := scopeResult{status: domain.Pass}
		for i, filter := range group {
			status := evalFilters(group[i:i+1], labels, complete)
			if filter.Label == "__name__" {
				if status == domain.Fail {
					candidate.status = domain.Fail
				}
				continue
			}
			value, present := labels[filter.Label]
			actual := "actual=" + strconv.Quote(value)
			if !present {
				actual = "label absent"
				if !complete {
					actual = "value unavailable"
				}
			}
			metric := labels["__name__"]
			if object, expected, ok := objectLabel(pod, metric, filter.Label, mappings); ok {
				actual += fmt.Sprintf(", Kubernetes %s=%q", object, expected)
				if status == domain.Pass && value != expected {
					status = domain.Unknown
					actual += ", conflicting Kubernetes and metric labels"
				}
			}
			candidate.add(status, metric+"{"+string(filter.AppendString(nil))+"}", actual)
			if status == domain.Fail || candidate.status == domain.Pass {
				candidate.status = status
			}
		}
		if candidate.status == domain.Pass {
			return candidate
		}
		best.alternative(candidate)
	}
	return best
}

func (g labelGate) describe() string {
	condition := "and on(" + strings.Join(g.keys, ",") + ") " + string(g.selector.AppendString(nil))
	if g.requireOne {
		condition += " == 1"
	}
	return condition
}

// Show the local observation even if the exported series is missing.
// Kubernetes metadata alone cannot prove the vector join actually works.
func (g labelGate) unavailable(pod domain.PodContext, reason string, mappings []domain.LabelMapping) scopeResult {
	r := unknown(g.describe(), reason)
	for _, group := range g.selector.LabelFilterss {
		for _, filter := range group {
			if object, value, ok := objectLabel(pod, g.metric, filter.Label, mappings); ok {
				r.add(domain.Unknown, string(filter.AppendString(nil)), fmt.Sprintf("Kubernetes %s=%q, metric unconfirmed", object, value))
			}
		}
	}
	return r
}
