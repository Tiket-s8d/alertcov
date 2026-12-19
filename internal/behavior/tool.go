package behavior

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"alertcov/internal/domain"
	"gopkg.in/yaml.v3"
)

// Request contains one isolated target and a complete dependency chain.
// No URL or credential from the live datasource is passed to vmalert-tool.
type Request struct {
	Alert      domain.Alert
	Recordings []domain.Alert
	Spec       domain.SemanticSpec
	Labels     map[string]string
	Gates      map[string]map[string]string
}

type Runner interface {
	Run(context.Context, Request) []domain.ConditionFinding
}

type Tool struct{ path string }

func NewTool(name string) (*Tool, error) {
	path, err := exec.LookPath(name)
	if err != nil {
		return nil, fmt.Errorf("cannot find vmalert-tool, install vmutils or specify --vmalert-tool: %w", err)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	return &Tool{path}, nil
}

func unknown(err error) []domain.ConditionFinding {
	return []domain.ConditionFinding{{Status: domain.Unknown, Condition: "vmalert-tool", Reason: err.Error()}}
}

func (t *Tool) Run(ctx context.Context, r Request) []domain.ConditionFinding {
	plan, err := buildPlan(r)
	if err != nil {
		return unknown(err)
	}
	dir, err := os.MkdirTemp("", "alertcov-")
	if err != nil {
		return unknown(err)
	}
	defer os.RemoveAll(dir)
	for file, doc := range map[string]any{"rules.yaml": plan.rules, "test.yaml": plan.tests} {
		data, err := yaml.Marshal(doc)
		if err != nil {
			return unknown(err)
		}
		if err = os.WriteFile(filepath.Join(dir, file), data, 0600); err != nil {
			return unknown(err)
		}
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, t.path, "unittest", "--files", "test.yaml", "--respectGroupInterval")
	cmd.Dir = dir
	cmd.Env = []string{"TMPDIR=" + dir, "TMP=" + dir, "TEMP=" + dir}
	if runtime.GOOS == "windows" {
		cmd.Env = append(cmd.Env, "SYSTEMROOT="+os.Getenv("SYSTEMROOT"))
	}
	var log cappedLog
	cmd.Stdout, cmd.Stderr = &log, &log
	err = cmd.Run()
	if ctx.Err() != nil {
		return unknown(ctx.Err())
	}
	return plan.verdict(log.String(), err)
}

type cappedLog struct{ buf bytes.Buffer }

func (l *cappedLog) String() string { return l.buf.String() }
func (l *cappedLog) Write(data []byte) (int, error) {
	if left := 32768 - l.buf.Len(); left > 0 {
		l.buf.Write(data[:min(len(data), left)])
	}
	return len(data), nil
}

// Only assertion mismatches constitute evidence of a failed behavior test.
// Unknown output formats, tool crashes and invalid fixtures never count as FAIL.
func (p plan) verdict(out string, execErr error) []domain.ConditionFinding {
	lines := "\n" + strings.ReplaceAll(out, "\r", "") + "\n"
	success := execErr == nil && strings.Contains(lines, "\nSUCCESS\n")
	mismatch := execErr != nil && strings.Contains(lines, "\nFAILED\n") && strings.Contains(lines, "exp:") && strings.Contains(lines, "got:")
	var results []domain.ConditionFinding
	failed := 0
	for _, c := range p.cases {
		status := domain.Pass
		if mismatch && strings.Contains(lines, "time: "+c.at.String()+",") {
			status = domain.Fail
			failed++
		}
		actual := c.want
		if status == domain.Fail {
			if c.want == "firing" {
				actual = "inactive"
			} else {
				actual = "firing"
			}
		}
		results = append(results, domain.ConditionFinding{Condition: c.name, Status: status, Reason: fmt.Sprintf("expected %s at %s, observed %s", c.want, c.at, actual)})
	}
	if success || (mismatch && failed > 0 && failed == strings.Count(lines, "got:")) {
		return results
	}
	detail := strings.TrimSpace(out)
	if len(detail) > 700 {
		detail = detail[:700] + "..."
	}
	return unknown(fmt.Errorf("unconfirmed tool result (%v): %s", execErr, detail))
}
