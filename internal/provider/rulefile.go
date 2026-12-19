package provider

import (
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"alertcov/internal/domain"
	"github.com/VictoriaMetrics/metricsql"
	"gopkg.in/yaml.v3"
)

// LoadRuleFile reads a single local vmalert rules file. Unsupported options
// are rejected so an offline inventory cannot silently omit evaluation settings.
func LoadRuleFile(path string) (domain.Inventory, error) {
	var inventory domain.Inventory
	f, err := os.Open(path)
	if err != nil {
		return inventory, err
	}
	defer f.Close()
	var config struct {
		Groups []struct {
			Name     string `yaml:"name"`
			Interval string `yaml:"interval"`
			Rules    []struct {
				Alert         string            `yaml:"alert"`
				Record        string            `yaml:"record"`
				Expr          string            `yaml:"expr"`
				For           string            `yaml:"for"`
				KeepFiringFor string            `yaml:"keep_firing_for"`
				Labels        map[string]string `yaml:"labels"`
				Annotations   map[string]string `yaml:"annotations"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	dec := yaml.NewDecoder(f)
	dec.KnownFields(true)
	if err := dec.Decode(&config); err != nil {
		return inventory, fmt.Errorf("rule file: %w", err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return inventory, fmt.Errorf("rule file must contain one YAML document")
	}
	if len(config.Groups) == 0 {
		return inventory, fmt.Errorf("rule file requires groups")
	}
	seen := map[string]bool{}
	for _, group := range config.Groups {
		if strings.TrimSpace(group.Name) == "" || seen[group.Name] || len(group.Rules) == 0 {
			return domain.Inventory{}, fmt.Errorf("invalid or duplicate rule group %q", group.Name)
		}
		seen[group.Name] = true
		interval := time.Minute
		if group.Interval != "" {
			interval, err = time.ParseDuration(group.Interval)
			if err != nil || interval <= 0 {
				return domain.Inventory{}, fmt.Errorf("invalid interval in group %q", group.Name)
			}
		}
		for _, rule := range group.Rules {
			if (rule.Alert == "") == (rule.Record == "") || strings.TrimSpace(rule.Alert+rule.Record) == "" || strings.TrimSpace(rule.Expr) == "" {
				return domain.Inventory{}, fmt.Errorf("rule in %q requires exactly one of alert or record and an expr", group.Name)
			}
			if _, err := metricsql.Parse(rule.Expr); err != nil {
				return domain.Inventory{}, fmt.Errorf("group %q rule %q: %w", group.Name, rule.Alert+rule.Record, err)
			}
			loaded := domain.Alert{Group: group.Name, Query: rule.Expr, Labels: rule.Labels, Interval: interval, DatasourceType: "prometheus"}
			for value, dst := range map[*string]*time.Duration{&rule.For: &loaded.For, &rule.KeepFiringFor: &loaded.KeepFiringFor} {
				if *value == "" {
					continue
				}
				d, e := time.ParseDuration(*value)
				if e != nil || d < 0 {
					return domain.Inventory{}, fmt.Errorf("invalid duration %q in group %q", *value, group.Name)
				}
				*dst = d
			}
			if rule.Alert != "" {
				loaded.Name = rule.Alert
				inventory.Alerts = append(inventory.Alerts, loaded)
			} else {
				if rule.For != "" || rule.KeepFiringFor != "" || len(rule.Annotations) != 0 {
					return domain.Inventory{}, fmt.Errorf("recording rule %q has alert-only fields", rule.Record)
				}
				loaded.Name = rule.Record
				inventory.Recordings = append(inventory.Recordings, loaded)
			}
		}
	}
	return inventory, nil
}
