package catalog

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"alertcov/internal/domain"
	"gopkg.in/yaml.v3"
	"k8s.io/apimachinery/pkg/labels"
)

func decode(path string, target any) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d := yaml.NewDecoder(f)
	d.KnownFields(true)
	if err := d.Decode(target); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	var extra any
	if err := d.Decode(&extra); err != io.EOF {
		return fmt.Errorf("%s: expected exactly one YAML document", path)
	}
	return nil
}

func Load(dir, profilePath string) (domain.Profile, []domain.Rule, error) {
	var profile domain.Profile
	if err := decode(profilePath, &profile); err != nil {
		return profile, nil, err
	}
	if strings.TrimSpace(profile.Name) == "" || len(profile.Rules) == 0 {
		return profile, nil, fmt.Errorf("profile needs a name and rules")
	}
	selector, err := labels.Parse(profile.LabelSelector)
	if err != nil {
		return profile, nil, fmt.Errorf("%s: invalid label_selector: %w", profilePath, err)
	}
	profile.LabelSelector = selector.String()
	var rules []domain.Rule
	seen := map[string]bool{}
	for _, id := range profile.Rules {
		if id == "" || filepath.Base(id) != id || strings.ContainsAny(id, "/\\:") || id == "." || id == ".." || seen[id] {
			return profile, nil, fmt.Errorf("invalid or duplicate rule ID %q", id)
		}
		seen[id] = true
		var rule domain.Rule
		if err := decode(filepath.Join(dir, id+".yaml"), &rule); err != nil {
			return profile, nil, err
		}
		if err := validate(id, rule); err != nil {
			return profile, nil, err
		}
		rules = append(rules, rule)
	}
	return profile, rules, nil
}

func validate(id string, r domain.Rule) error {
	if r.ID != id || r.Name == "" || r.Severity == "" {
		return fmt.Errorf("%s: ID, name and severity are required", id)
	}
	if id != "kubernetes.crashloop" || r.Scope.Resource != "container" {
		return fmt.Errorf("%s: unsupported scenario or resource", id)
	}
	if len(r.Match.AlertNames) == 0 && len(r.Match.Labels) == 0 && !r.MatchesExpression() {
		return fmt.Errorf("%s: at least one matcher is required", id)
	}
	sem := r.SemanticDefinition()
	if !regexp.MustCompile("^[a-zA-Z_:][a-zA-Z0-9_:]*$").MatchString(sem.Metric) {
		return fmt.Errorf("%s: invalid semantic metric", id)
	}
	for key := range sem.Labels {
		if !regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*$").MatchString(key) || key == "__name__" || key == "namespace" || key == "pod" || key == "container" {
			return fmt.Errorf("%s: invalid semantic label %q", id, key)
		}
	}
	if sem.Condition.Matches(0) || !sem.Condition.Matches(1) {
		return fmt.Errorf("%s: semantic condition must detect a binary metric changing from 0 to 1", id)
	}
	for _, name := range r.Match.AlertNames {
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("%s: empty alert name", id)
		}
	}
	for key, value := range r.Match.Labels {
		if key == "" || value == "" {
			return fmt.Errorf("%s: empty matching label", id)
		}
	}
	required := map[domain.CheckType]bool{domain.Exists: true, domain.Scope: true, domain.Health: true}
	for _, check := range r.Checks {
		if !required[check.Type] {
			return fmt.Errorf("%s: unknown or duplicate check %q", id, check.Type)
		}
		delete(required, check.Type)
	}
	if len(required) != 0 {
		return fmt.Errorf("%s: all three checks are required", id)
	}
	return nil
}
