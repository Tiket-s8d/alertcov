package provider

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestLoadRuleFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "rules.yaml")
	write := func(body string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("groups:\n- name: g\n  interval: 30s\n  rules:\n  - record: foo\n    expr: up\n  - alert: Down\n    expr: foo == 0\n    for: 2m\n    keep_firing_for: 30s\n    labels: {severity: critical}\n    annotations: {summary: down}\n")
	inv, err := LoadRuleFile(path)
	if err != nil || len(inv.Alerts) != 1 || len(inv.Recordings) != 1 {
		t.Fatalf("%+v %v", inv, err)
	}
	a := inv.Alerts[0]
	if a.For != 2*time.Minute || a.KeepFiringFor != 30*time.Second || a.Interval != 30*time.Second || a.Health != "" || a.Labels["severity"] != "critical" {
		t.Fatalf("%+v", a)
	}
	for _, bad := range []string{
		"groups: []",
		"groups: [{name: g, rules: [{alert: a, expr: 'sum('}]}]",
		"groups: [{name: g, rules: [{alert: a, record: b, expr: up}]}]",
		"groups: [{name: g, rules: [{alert: a, expr: up, for: nope}]}]",
		"groups: [{name: g, rules: [{record: r, expr: up, for: 1m}]}]",
		"groups: [{name: g, rules: [{alert: a, expr: up, vmalert_field: true}]}]",
		"groups: [{name: g, rules: [{alert: a, expr: up}]}]\n---\ngroups: []",
	} {
		write(bad)
		if got, err := LoadRuleFile(path); err == nil || len(got.Alerts) != 0 {
			t.Errorf("accepted %q: %+v %v", bad, got, err)
		}
	}
}

func TestExampleRuleFile(t *testing.T) {
	inv, err := LoadRuleFile(filepath.Join("..", "..", "examples", "alerts.yaml"))
	if err != nil || len(inv.Alerts) != 11 || len(inv.Recordings) != 1 {
		t.Fatalf("%+v %v", inv, err)
	}
}
