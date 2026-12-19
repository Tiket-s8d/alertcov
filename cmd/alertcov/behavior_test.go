package main

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"alertcov/internal/domain"
)

func TestBehaviorFlags(t *testing.T) {
	for _, tc := range []struct {
		flags []string
		want  string
	}{
		{[]string{"--mode", "unknown"}, "invalid --mode"},
		{[]string{"--rule-file", "x"}, "--mode behavioral"},
		{[]string{"--mode", "behavioral", "--fixture", "x"}, "requires --rule-file"},
		{[]string{"--mode", "behavioral", "--rule-file", "x", "--vm", "http://unused"}, "without live endpoints"},
		{[]string{"--mode", "behavioral", "--rule-file", "x", "--vmalert-tool", "./missing-xyz"}, "cannot find vmalert-tool"},
	} {
		args := append([]string{"audit", "--rules", "../../rules", "--profile", "../../profiles/kubernetes-full.yaml"}, tc.flags...)
		var out bytes.Buffer
		err := run(t.Context(), args, &out, &out)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.want, err)
		}
	}
}

func TestShippedBehaviorExamples(t *testing.T) {
	tool := os.Getenv("VMALERT_TOOL")
	if tool == "" {
		t.Skip("set VMALERT_TOOL to run real offline audit")
	}
	args := []string{"audit", "--mode", "behavioral", "--rule-file", "../../examples/alerts.yaml", "--format", "json", "--stats", "--rules", "../../rules", "--profile", "../../profiles/kubernetes-full.yaml", "--vmalert-tool", tool}
	var out, logs bytes.Buffer
	if err := run(t.Context(), args, &out, &logs); err != nil {
		t.Fatal(err)
	}
	var got []domain.Report
	if err := json.Unmarshal(out.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Mode != "behavioral-offline" || got[0].Coverage.Pass != 11 || !strings.Contains(logs.String(), "vm_requests=0") {
		t.Fatalf("offline: %s %s", out.String(), logs.String())
	}
	n := 0
	for _, s := range got[0].Scenarios {
		for _, c := range s.Candidates {
			if c.Checks[2].Status != domain.Skipped {
				t.Errorf("%s: fake health", s.RuleID)
			}
			for _, f := range c.Targets {
				if f.Behavior != domain.Pass {
					continue
				}
				n++
				for _, want := range []string{"healthy", "failure", "recovery", "neighbor"} {
					found := false
					for _, check := range f.Conditions {
						if check.Condition == want && check.Status == domain.Pass {
							found = true
						}
					}
					if !found {
						t.Errorf("%s %s: missing %s", s.RuleID, f.Pod, want)
					}
				}
			}
		}
	}
	if n != 15 {
		t.Fatalf("expected 15 target/reason cases, got %d", n)
	}
}
