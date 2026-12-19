package domain

import (
	"fmt"
	"regexp"

	"k8s.io/apimachinery/pkg/util/validation"
)

type LabelMapping struct {
	Metric string `yaml:"metric"`
	Label  string `yaml:"label"`
	Source string `yaml:"source"`
	Key    string `yaml:"key"`
}

var mappingMetric = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
var mappingLabel = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func ValidateLabelMappings(mappings []LabelMapping) error {
	seen := make(map[[2]string]bool)
	for _, m := range mappings {
		if !mappingMetric.MatchString(m.Metric) || !mappingLabel.MatchString(m.Label) || m.Label == "__name__" || (m.Source != "pod" && m.Source != "node") || len(validation.IsQualifiedName(m.Key)) != 0 {
			return fmt.Errorf("invalid label mapping: %+v", m)
		}
		k := [2]string{m.Metric, m.Label}
		if seen[k] {
			return fmt.Errorf("duplicate label mapping: %s.%s", m.Metric, m.Label)
		}
		seen[k] = true
	}
	return nil
}
