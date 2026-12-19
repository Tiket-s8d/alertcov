package catalog

import (
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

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
	switch r.Scope.Resource {
	case "container", "init_container", "pod":
	default:
		return fmt.Errorf("%s: unsupported resource %q", id, r.Scope.Resource)
	}
	if r.Scope.Include != "" && (r.Scope.Resource != "pod" || (r.Scope.Include != "failed" && r.Scope.Include != "deleting")) {
		return fmt.Errorf("%s: invalid scope.include", id)
	}
	if r.Semantic == nil && id != "kubernetes.crashloop" {
		return fmt.Errorf("%s: semantic definition required", id)
	}
	if len(r.Match.AlertNames) == 0 && len(r.Match.Labels) == 0 && !r.MatchesExpression() {
		return fmt.Errorf("%s: at least one matcher is required", id)
	}
	for _, sem := range r.SemanticDefinitions() {
		if !slices.Equal(sem.Alternatives, r.SemanticDefinition().Alternatives) {
			return fmt.Errorf("%s: semantic alternatives must share the same required reasons", id)
		}
		if !regexp.MustCompile("^[a-zA-Z_:][a-zA-Z0-9_:]*$").MatchString(sem.Metric) {
			return fmt.Errorf("%s: invalid semantic metric", id)
		}
		for key := range sem.Labels {
			if !regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*$").MatchString(key) || key == "__name__" || key == "namespace" || key == "pod" || key == "container" {
				return fmt.Errorf("%s: invalid semantic label %q", id, key)
			}
		}
		if err := validateSemantic(sem); err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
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

func validateSemantic(s domain.SemanticSpec) error {
	if _, ok := s.Labels["reason"]; ok && len(s.Alternatives) > 0 {
		return fmt.Errorf("choose either reasons or labels.reason")
	}
	seen := map[string]bool{}
	for _, reason := range s.Alternatives {
		if strings.TrimSpace(reason) == "" || seen[reason] {
			return fmt.Errorf("empty or duplicate reason %q", reason)
		}
		seen[reason] = true
	}
	if s.Mode == "recent_oom" || s.Mode == "increase" {
		window, err := time.ParseDuration(s.Window)
		if err != nil || window < time.Second {
			return fmt.Errorf("positive window of at least 1s required")
		}
	} else if s.Window != "" {
		return fmt.Errorf("unexpected window for mode %q", s.Mode)
	}
	c := s.Condition
	if math.IsNaN(c.Value) || math.IsInf(c.Value, 0) {
		return fmt.Errorf("invalid threshold")
	}
	switch s.Mode {
	case "recent_oom":
		if s.Labels["reason"] != "OOMKilled" {
			return fmt.Errorf("recent_oom requires reason OOMKilled")
		}
		fallthrough
	case "", "binary":
		if c.Matches(0) || !c.Matches(1) {
			return fmt.Errorf("condition must detect 1 and reject 0")
		}
	case "increase", "terminating":
		if s.Mode == "increase" && c.Operator == ">" && c.Value == 0 {
			return nil
		}
		if (c.Operator != ">" && c.Operator != ">=") || c.Value <= 0 {
			return fmt.Errorf("expected a positive threshold with > or >=")
		}
	default:
		return fmt.Errorf("unsupported mode %q", s.Mode)
	}
	return nil
}
