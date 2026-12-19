package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"alertcov/internal/behavior"
	"alertcov/internal/catalog"
	"alertcov/internal/domain"
	"alertcov/internal/engine"
	"alertcov/internal/provider"

	"github.com/VictoriaMetrics/metricsql"
)

// Text mentions are diagnostic only. They never count as coverage.
func explainMissingMatch(out io.Writer, rule domain.Rule, inventory domain.Inventory) {
	fmt.Fprintf(out, "%s: no match in vmalert /api/v1/rules (alerts=%d recordings=%d)\n", rule.ID, len(inventory.Alerts), len(inventory.Recordings))
	seen := map[string]bool{}
	for _, spec := range rule.SemanticDefinitions() {
		if seen[spec.Metric] {
			continue
		}
		seen[spec.Metric] = true
		var alerts, recordings int
		for _, a := range inventory.Alerts {
			if !strings.Contains(a.Query, spec.Metric) {
				continue
			}
			alerts++
			reason := "selector or expression does not match the configured scenario"
			if a.DatasourceType != "" && a.DatasourceType != "prometheus" {
				reason = fmt.Sprintf("unsupported datasource %q", a.DatasourceType)
			} else if _, err := metricsql.Parse(a.Query); err != nil {
				reason = "MetricsQL parse error: " + err.Error()
			}
			fmt.Fprintf(out, "  %s (%s): %s\n", a.Name, a.Group, reason)
		}
		for _, recording := range inventory.Recordings {
			if strings.Contains(recording.Query, spec.Metric) {
				recordings++
			}
		}
		fmt.Fprintf(out, "  %s: direct mentions in alerts=%d recordings=%d\n", spec.Metric, alerts, recordings)
	}
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return
		}
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Fprintln(out, "Usage: alertcov audit [flags] | alertcov validate [flags] | alertcov simulate --rule FILE --case FILE [--expr QUERY]")
		return nil
	}
	if args[0] == "simulate" {
		return runSimulation(args[1:], out, stderr)
	}
	if args[0] != "audit" && args[0] != "validate" {
		return fmt.Errorf("unknown command %q", args[0])
	}
	f := flag.NewFlagSet(args[0], flag.ContinueOnError)
	f.SetOutput(stderr)
	rulesDir := f.String("rules", "rules", "directory containing YAML rules")
	profilePath := f.String("profile", "profiles/kubernetes-deployment.yaml", "YAML profile")
	kubeconfig := f.String("kubeconfig", "", "kubeconfig path (default Kubernetes loading rules)")
	namespace := f.String("namespace", "", "namespace to audit (empty = all)")
	cluster := f.String("cluster", "", "logical cluster name")
	clusterLabel := f.String("cluster-label", "", "metric cluster label, e.g. cluster")
	vmAlert := f.String("vmalert", "", "vmalert base URL")
	vm := f.String("vm", "", "VictoriaMetrics query base URL")
	format := f.String("format", "table", "table or json")
	details := f.Bool("details", false, "show scenario and candidate evidence in table")
	var handoff, mode, toolPath, ruleFile, fixturePath string
	if args[0] == "audit" {
		f.StringVar(&mode, "mode", "static", "static, behavioral, or full (separate reports)")
		f.StringVar(&toolPath, "vmalert-tool", "vmalert-tool", "path to the vmalert-tool binary from vmutils")
		f.StringVar(&ruleFile, "rule-file", "", "local vmalert rules instead of live infrastructure (behavioral only)")
		f.StringVar(&fixturePath, "fixture", "", "synthetic target and join labels for --rule-file")
		f.StringVar(&handoff, "handoff", "", "write Markdown tasks for an agent to this file")
	}
	timeout := f.Duration("timeout", 2*time.Minute, "overall audit timeout")
	workers := f.Int("workers", 4, "maximum concurrent workload checks")
	stats := f.Bool("stats", false, "print audit duration and VictoriaMetrics query counts to stderr")
	if err := f.Parse(args[1:]); err != nil {
		return err
	}
	if f.NArg() != 0 {
		return fmt.Errorf("unexpected argument %q", f.Arg(0))
	}
	profile, rules, err := catalog.Load(*rulesDir, *profilePath)
	if err != nil {
		return err
	}
	if args[0] == "validate" {
		fmt.Fprintf(out, "Valid profile %s (%d rules)\n", profile.Name, len(rules))
		return nil
	}
	if mode != "static" && mode != "behavioral" && mode != "full" {
		return fmt.Errorf("invalid --mode %q", mode)
	}
	if ruleFile != "" && (mode != "behavioral" || *vmAlert != "" || *vm != "" || *kubeconfig != "") {
		return fmt.Errorf("--rule-file requires --mode behavioral without live endpoints or kubeconfig")
	}
	if ruleFile == "" && fixturePath != "" {
		return fmt.Errorf("--fixture requires --rule-file")
	}
	if ruleFile == "" && (*vmAlert == "" || *vm == "") {
		return fmt.Errorf("audit requires --vmalert and --vm")
	}
	if *format != "table" && *format != "json" {
		return fmt.Errorf("unsupported format %q", *format)
	}
	if *timeout <= 0 {
		return fmt.Errorf("timeout must be positive")
	}
	if *workers < 1 || *workers > 64 {
		return fmt.Errorf("workers must be between 1 and 64")
	}
	if *clusterLabel != "" {
		if *cluster == "" || !regexp.MustCompile("^[a-zA-Z_][a-zA-Z0-9_]*$").MatchString(*clusterLabel) {
			return fmt.Errorf("valid --cluster and --cluster-label required")
		}
		for _, reserved := range []string{"__name__", "namespace", "pod", "container", "reason"} {
			if *clusterLabel == reserved {
				return fmt.Errorf("reserved cluster label %q", reserved)
			}
		}
		for _, rule := range rules {
			for _, sem := range rule.SemanticDefinitions() {
				if _, exists := sem.Labels[*clusterLabel]; exists {
					return fmt.Errorf("cluster label %q overlaps semantic labels in rule %s", *clusterLabel, rule.ID)
				}
			}
		}
	}
	started := time.Now()
	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	var tool *behavior.Tool
	if mode != "static" {
		tool, err = behavior.NewTool(toolPath)
		if err != nil {
			return err
		}
	}
	var workloads []domain.Workload
	var inventory domain.Inventory
	var fixture *engine.Fixture
	if ruleFile != "" {
		inventory, err = provider.LoadRuleFile(ruleFile)
		if err != nil {
			return err
		}
		var w domain.Workload
		w, fixture, err = offlineTarget(*namespace, *cluster, fixturePath)
		if err != nil {
			return err
		}
		workloads = []domain.Workload{w}
	} else {
		snapshot, err := provider.LoadKubernetes(ctx, *kubeconfig, *namespace, *cluster, profile.LabelSelector)
		if err != nil {
			return err
		}
		workloads = snapshot.Workloads
		if snapshot.NodeError != nil {
			fmt.Fprintf(stderr, "warning: Kubernetes Node labels unavailable (list nodes): %v\n", snapshot.NodeError)
		}
		inventory, err = (provider.HTTP{Base: *vmAlert, Token: os.Getenv("ALERTCOV_VMALERT_TOKEN")}).Inventory(ctx)
		if err != nil {
			return fmt.Errorf("load vmalert inventory: %w", err)
		}
	}
	metrics := provider.HTTP{Base: *vm, Token: os.Getenv("ALERTCOV_VM_TOKEN")}
	if *stats {
		metrics.Stats = &provider.QueryStats{}
		defer func() {
			fmt.Fprintf(stderr, "workloads=%d rules=%d vm_requests=%d vm_errors=%d duration=%s\n", len(workloads), len(rules), metrics.Stats.Requests.Load(), metrics.Stats.Errors.Load(), time.Since(started).Round(time.Millisecond))
		}()
	}
	e := engine.Engine{Metrics: metrics, ClusterLabel: *clusterLabel, Now: time.Now(), LabelMappings: profile.LabelMappings}
	matches := make(map[string][]engine.MatchedAlert, len(rules))
	plans := make(map[string]engine.BehaviorPlan, len(rules))
	for _, r := range rules {
		if mode != "static" {
			plans[r.ID] = engine.PrepareBehavior(r, inventory)
		}
		if mode == "behavioral" {
			continue
		}
		matches[r.ID] = engine.MatchAlerts(r, inventory.Alerts, inventory.Recordings...)
		if *details && len(matches[r.ID]) == 0 {
			explainMissingMatch(stderr, r, inventory)
		}
	}
	modes := []string{mode}
	if mode == "full" {
		modes = []string{"static", "behavioral"}
	}
	reports := make([]domain.Report, len(workloads)*len(modes))
	var wg sync.WaitGroup
	concurrency := min(*workers, len(workloads))
	for worker := range concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := worker; i < len(workloads); i += concurrency {
				w := workloads[i]
				for j, current := range modes {
					report := domain.Report{Workload: w, Profile: profile.Name}
					if mode != "static" {
						report.Mode = current
					}
					if fixture != nil {
						report.Mode = "behavioral-offline"
					}
					for _, r := range rules {
						if ctx.Err() != nil {
							return
						}
						if current == "behavioral" {
							report.Scenarios = append(report.Scenarios, e.EvaluateBehavior(ctx, w, plans[r.ID], tool, fixture))
						} else {
							report.Scenarios = append(report.Scenarios, e.Evaluate(ctx, w, r, matches[r.ID]))
						}
					}
					report.Coverage = domain.Calculate(report.Scenarios)
					reports[i*len(modes)+j] = report
				}
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if handoff != "" {
		if err := writeHandoff(handoff, reports, rules, profile, e.Now); err != nil {
			return fmt.Errorf("handoff: %w", err)
		}
	}
	if *format == "json" {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(reports)
	}
	return printTable(out, reports, *details)
}

func printTable(out io.Writer, reports []domain.Report, details bool) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if len(reports) > 0 && reports[0].Mode != "" {
		fmt.Fprint(w, "MODE\t")
	}
	fmt.Fprintln(w, "WORKLOAD\tPROFILE\tPASS\tFAIL\tUNKNOWN\tSKIPPED\tCOVERAGE")
	for _, r := range reports {
		c := r.Coverage
		percentage := "N/A"
		if c.Percent != nil {
			percentage = fmt.Sprintf("%.1f%%", *c.Percent)
		}
		if r.Mode != "" {
			fmt.Fprintf(w, "%s\t", r.Mode)
		}
		fmt.Fprintf(w, "%s/%s\t%s\t%d\t%d\t%d\t%d\t%s\n", r.Workload.Namespace, r.Workload.Name, r.Profile, c.Pass, c.Fail, c.Unknown, c.Skipped, percentage)
	}
	if err := w.Flush(); err != nil {
		return err
	}
	if details {
		for _, r := range reports {
			if r.Mode != "" {
				fmt.Fprintf(out, "\n[%s]", r.Mode)
			}
			fmt.Fprintf(out, "\n%s/%s\n", r.Workload.Namespace, r.Workload.Name)
			for _, s := range r.Scenarios {
				fmt.Fprintf(out, "  %s %s: %s\n", s.Status, s.RuleID, s.Reason)
				for _, a := range s.Candidates {
					if a.Alert != "" {
						fmt.Fprintf(out, "    %s (%s)\n", a.Alert, a.Group)
					}
					if a.Expression != "" {
						fmt.Fprintf(out, "      expression: %s\n", a.Expression)
					}
					if a.ResolvedSelector != "" {
						fmt.Fprintf(out, "      source selector: %s\n", a.ResolvedSelector)
					}
					if len(a.RecordingRules) > 0 {
						fmt.Fprintf(out, "      recording rules: %v\n", a.RecordingRules)
					}
					for _, c := range a.Checks {
						fmt.Fprintf(out, "      %s %s: %s\n", c.Status, c.Type, c.Reason)
					}
					for _, target := range a.Targets {
						if target.Scope == domain.Pass && len(target.Conditions) == 0 {
							continue
						}
						if target.Behavior != "" {
							fmt.Fprintf(out, "      %s (scope=%s behavior=%s)", target.Container.String(), target.Scope, target.Behavior)
						} else {
							fmt.Fprintf(out, "      %s %s", target.Scope, target.Container.String())
						}
						if target.Node != "" {
							fmt.Fprintf(out, " node=%s", target.Node)
						}
						fmt.Fprintln(out)
						for _, condition := range target.Conditions {
							fmt.Fprintf(out, "        %s %s — %s\n", condition.Status, condition.Condition, condition.Reason)
						}
					}
				}
			}
		}
	}
	return nil
}
