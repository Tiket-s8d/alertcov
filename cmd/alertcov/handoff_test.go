package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"alertcov/internal/domain"
)

func TestHandoffFindings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.md")
	report := domain.Report{Workload: domain.Workload{Namespace: "ns", Name: "api"}}
	profile := domain.Profile{Name: "example"}
	for _, status := range []domain.Status{domain.Pass, domain.Skipped, domain.Unknown, domain.Fail} {
		report.Scenarios = append(report.Scenarios, domain.Scenario{RuleID: string(status), Status: status, Candidates: []domain.Candidate{{Checks: []domain.Check{{Type: domain.Health, Status: status, Reason: "stale"}}}}})
	}
	if err := writeHandoff(path, []domain.Report{report}, nil, profile, time.Now()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || strings.Count(string(data), " · ns/api · ") != 2 || !strings.Contains(string(data), "Уточнить покрытие") || !strings.Contains(string(data), "Восстановить вычисление") {
		t.Fatalf("unexpected tasks %v: %s", err, data)
	}
	if err := writeHandoff(path, nil, nil, profile, time.Now()); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "Выборка пуста") || strings.Contains(string(data), "ns/api") {
		t.Fatal("stale tasks")
	}
	if err := os.WriteFile(path, []byte("notes"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := writeHandoff(path, nil, nil, profile, time.Now()); err == nil {
		t.Fatal("overwrote unrelated document")
	}
}
