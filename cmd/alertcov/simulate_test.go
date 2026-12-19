package main

import (
	"bytes"
	"strings"
	"testing"
)

func TestSimulationCLI(t *testing.T) {
	for _, tc := range []struct {
		name, rule, sample, expr, wantError, wantOutput string
	}{
		{"new custom rule", "examples/queue-depth", "queue-depth", "", "", "PASS expression"},
		{"different threshold", "examples/queue-depth", "queue-depth", "app_queue_depth > 99", "does not match", "healthy_fires=true"},
		{"OOM with instance join", "rules/kubernetes.oomkilled", "oom", "", "", "PASS expression"},
		{"join drops failure", "rules/kubernetes.oomkilled", "oom", `increase(container_oom_events_total[7m]) > 0 and on(instance) node_labels{owner="other"}`, "expected no alert", "failure_fires=false"},
		{"static mismatch even when samples pass", "rules/kubernetes.oomkilled", "oom", `increase(container_oom_events_total[7m]) > 0.5`, "not confirmed", "failure_fires=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"simulate", "--rule", "../../" + tc.rule + ".yaml", "--case", "../../examples/" + tc.sample + "-case.yaml"}
			if tc.expr != "" {
				args = append(args, "--expr", tc.expr)
			}
			var out, stderr bytes.Buffer
			err := run(t.Context(), args, &out, &stderr)
			if (err == nil) != (tc.wantError == "") || (err != nil && !strings.Contains(err.Error(), tc.wantError)) || !strings.Contains(out.String(), tc.wantOutput) {
				t.Fatalf("output=%q stderr=%q err=%v", out.String(), stderr.String(), err)
			}
		})
	}
}
