package engine

import "alertcov/internal/domain"

// Loaded rules have already been normalized by the catalog. Support older
// programmatically constructed specs as well.
func legacyDefaults(s domain.SemanticSpec) domain.SemanticSpec {
	normalized, err := domain.NormalizeLegacy(s)
	if err != nil {
		return s
	}
	return normalized
}
