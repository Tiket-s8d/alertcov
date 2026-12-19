package engine

import (
	"testing"

	"alertcov/internal/domain"
)

func TestConfiguredLabelMapping(t *testing.T) {
	pod := domain.PodContext{Labels: map[string]string{"owner": "payments"}, NodeLabels: map[string]string{"department": "infra"}}
	mappings := []domain.LabelMapping{{Metric: "custom_labels", Label: "department", Source: "node", Key: "department"}}
	name, value, ok := objectLabel(pod, "custom_labels", "department", mappings)
	if !ok || name != "Node department" || value != "infra" {
		t.Fatalf("%s %s %v", name, value, ok)
	}
	if _, _, ok := objectLabel(pod, "node_labels", "owner", nil); ok {
		t.Fatal("unconfigured owner must not map to Pod")
	}
}

func TestValidateLabelMappings(t *testing.T) {
	m := domain.LabelMapping{Metric: "node_labels", Label: "owner", Source: "pod", Key: "owner"}
	for _, mappings := range [][]domain.LabelMapping{{m, m}, {{Metric: "x", Label: "y", Source: "bad", Key: "z"}}, {{Metric: "x", Label: "y", Source: "pod"}}} {
		if domain.ValidateLabelMappings(mappings) == nil {
			t.Fatalf("accepted %+v", mappings)
		}
	}
	if err := domain.ValidateLabelMappings([]domain.LabelMapping{m}); err != nil {
		t.Fatal(err)
	}
}
