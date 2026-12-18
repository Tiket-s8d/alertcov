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
		report.Scenarios = append(report.Scenarios, domain.Scenario{RuleID: string(status), Status: status, Candidates: []domain.Candidate{{Checks: []domain.Check{{Type: domain.Scope, Status: domain.Pass}, {Type: domain.Health, Status: status, Reason: "stale"}}}}})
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

func TestHandoffRecommendations(t *testing.T) {
	target := func(name string, scope domain.Status) domain.TargetFinding {
		return domain.TargetFinding{Container: domain.Container{Pod: "api-1", Name: name}, Scope: scope}
	}
	candidate := func(name string, health domain.Status, targets ...domain.TargetFinding) domain.Candidate {
		return domain.Candidate{Alert: name, Targets: targets, Checks: []domain.Check{
			{Type: domain.Exists, Status: domain.Pass},
			{Type: domain.Health, Status: health},
			{Type: domain.Scope, Status: domain.Fail},
		}}
	}
	s := domain.Scenario{Status: domain.Fail, Candidates: []domain.Candidate{
		candidate("excluded", domain.Pass, target("app", domain.Fail), target("sidecar", domain.Pass), target("other", domain.Unknown)),
		candidate("stale", domain.Fail, target("app", domain.Pass), target("sidecar", domain.Fail), target("other", domain.Fail)),
	}}
	got := actionFor(s)
	if strings.Contains(got, "sidecar") || strings.Contains(got, "Исправить область") || !strings.Contains(got, "Восстановить вычисление") || !strings.Contains(got, "stale") || !strings.Contains(got, "api-1/app") || !strings.Contains(got, "UNKNOWN") || !strings.Contains(got, "api-1/other") {
		t.Fatal(got)
	}
	first, second := target("init", domain.Pass), target("init", domain.Fail)
	first.Reason = "ImagePullBackOff"
	second.Reason = "ErrImagePull"
	s.Candidates = []domain.Candidate{candidate("images", domain.Pass, first, second)}
	got = actionFor(s)
	if !strings.Contains(got, "ErrImagePull") || strings.Contains(got, "ImagePullBackOff") || !strings.Contains(got, "Исправить область") {
		t.Fatal(got)
	}
	s.Candidates = []domain.Candidate{candidate("not-ready", domain.Pass, target("", domain.Fail))}
	got = actionFor(s)
	if !strings.Contains(got, "api-1.") || strings.Contains(got, "api-1/") {
		t.Fatal(got)
	}
	s.Candidates = []domain.Candidate{
		candidate("specific", domain.Fail, target("app", domain.Pass), target("sidecar", domain.Fail)),
		candidate("shared", domain.Fail, target("app", domain.Pass), target("sidecar", domain.Pass)),
	}
	got = actionFor(s)
	if strings.Contains(got, "specific") || !strings.Contains(got, "shared") || strings.Count(got, "Восстановить вычисление") != 1 {
		t.Fatal(got)
	}
}
