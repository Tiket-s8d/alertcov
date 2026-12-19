package engine

import "alertcov/internal/domain"

const terminationTimestamp = "kube_pod_container_status_last_terminated_timestamp"

// Compatibility defaults for profiles created before detect.any_of.
func legacyDefaults(s domain.SemanticSpec) domain.SemanticSpec {
	switch s.Mode {
	case "recent_oom":
		s.Requires = &domain.TimestampRequirement{Metric: terminationTimestamp, MaxAge: s.Window, On: []string{"namespace", "pod", "container"}}
		s.Mode = "binary"
		s.Window = ""
	case "terminating":
		s.Mode = "age"
	case "", "binary":
		if s.HealthyLabels == nil {
			switch s.Metric {
			case "kube_pod_status_phase":
				s.HealthyLabels = map[string]string{"phase": "Running"}
			case "kube_pod_status_ready":
				s.HealthyLabels = map[string]string{"condition": "true"}
			}
		}
	}
	return s
}
