package engine

import (
	"alertcov/internal/domain"
	"slices"
)

func targetsFor(w domain.Workload, r domain.Rule) []domain.Container {
	targets := w.Containers
	switch r.Scope.Resource {
	case "init_container":
		targets = w.InitContainers
	case "pod":
		pods := make([]string, 0, len(w.Containers))
		for _, c := range w.Containers {
			pods = append(pods, c.Pod)
		}
		switch r.Scope.Include {
		case "failed":
			pods = append(pods, w.FailedPods...)
		case "deleting":
			pods = append(pods, w.DeletingPods...)
		}
		slices.Sort(pods)
		targets = nil
		for _, pod := range slices.Compact(pods) {
			targets = append(targets, domain.Container{Pod: pod})
		}
	}
	reasons := r.SemanticDefinition().Alternatives
	if len(reasons) == 0 {
		return targets
	}
	expanded := make([]domain.Container, 0, len(targets)*len(reasons))
	for _, target := range targets {
		for _, reason := range reasons {
			target.Reason = reason
			expanded = append(expanded, target)
		}
	}
	return expanded
}
