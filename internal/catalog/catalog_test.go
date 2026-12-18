package catalog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCatalogValidation(t *testing.T) {
	dir := t.TempDir()
	base, err := os.ReadFile("../../rules/kubernetes.frequent_restarts.yaml")
	if err != nil {
		t.Fatal(err)
	}
	profile := "name: custom\nrules: [custom.rule]\n"
	rule := strings.ReplaceAll(string(base), "kubernetes.frequent_restarts", "custom.rule")
	for _, tt := range []struct {
		name, profile, rule string
		valid               bool
	}{
		{"custom ID", profile, rule, true},
		{"duplicate", strings.Replace(profile, "custom.rule", "custom.rule, custom.rule", 1), rule, false},
		{"traversal", "name: invalid\nrules: [../custom]", rule, false},
		{"invalid window", profile, strings.Replace(rule, "15m", "-1s", 1), false},
		{"unknown resource", profile, strings.Replace(rule, "resource: container", "resource: node", 1), false},
		{"unknown field", profile, rule + "\nunexpected: true", false},
		{"extra document", profile, rule + "\n---\nname: extra", false},
		{"missing check", profile, strings.Replace(rule, "alert_health", "alert_scope", 1), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(dir, "profile.yaml")
			if err := os.WriteFile(path, []byte(tt.profile), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "custom.rule.yaml"), []byte(tt.rule), 0600); err != nil {
				t.Fatal(err)
			}
			_, _, err := Load(dir, path)
			if (err == nil) != tt.valid {
				t.Fatalf("unexpected result: %v", err)
			}
		})
	}
}
