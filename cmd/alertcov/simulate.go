package main

import (
	"flag"
	"fmt"
	"io"

	"alertcov/internal/catalog"
	"alertcov/internal/engine"
	"alertcov/internal/simulate"
)

func runSimulation(args []string, out, stderr io.Writer) error {
	f := flag.NewFlagSet("simulate", flag.ContinueOnError)
	f.SetOutput(stderr)
	rulePath := f.String("rule", "", "path to one YAML rule")
	casePath := f.String("case", "", "YAML expression and two sets of regular samples")
	expr := f.String("expr", "", "override the case expression")
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != 0 || *rulePath == "" || *casePath == "" {
		return fmt.Errorf("simulate requires --rule FILE --case FILE [--expr QUERY]")
	}
	rule, err := catalog.LoadRule(*rulePath)
	if err != nil {
		return err
	}
	var c simulate.Case
	if err := catalog.DecodeFile(*casePath, &c); err != nil {
		return err
	}
	if *expr != "" {
		c.Expr = *expr
	}
	result, err := simulate.Run(c)
	if err != nil {
		return fmt.Errorf("simulate %s: %w", rule.ID, err)
	}
	fmt.Fprintf(out, "%s: healthy_fires=%t failure_fires=%t\n", rule.ID, result.HealthyFires, result.FailureFires)
	if err := engine.CheckExpression(rule, c.Expr); err != nil {
		return fmt.Errorf("expression not confirmed for %s: %w", rule.ID, err)
	}
	if result.HealthyFires || !result.FailureFires {
		return fmt.Errorf("expected no alert for healthy samples and an alert for failure samples")
	}
	fmt.Fprintln(out, "PASS expression and sample cases")
	return nil
}
