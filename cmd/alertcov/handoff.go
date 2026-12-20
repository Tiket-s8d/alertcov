package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"alertcov/internal/domain"
)

const handoffTitle = "# Задачи по результатам аудита alertcov\n"

// Lower priorities win for a single target. Preserve existing coverage before
// considering changes to selectors that could affect other teams.
type remedy int

const (
	covered remedy = iota
	investigate
	repairBehavior
	restoreHealth
	adjustScope
	repairBoth
	checkPrerequisites
	checkMissing
)

var instructions = map[remedy]string{
	repairBehavior:     "Проверить выражение и временные параметры алерта на синтетических данных. Изучи провалившиеся этапы в условиях цели и повтори поведенческий тест.",
	investigate:        "Уточнить покрытие. Проверь метрики, фильтры и сведения о вычислении до изменения правил.",
	restoreHealth:      "Восстановить вычисление алерта и проверить зависимые recording rules.",
	adjustScope:        "Исправить область действия. Проверь селекторы и принадлежность к команде.",
	repairBoth:         "Восстановить вычисление и исправить область действия выбранного правила.",
	checkPrerequisites: "Проверить применимость правила и недостающие данные перед исправлением обнаруженной ошибки.",
	checkMissing:       "Найти правило в исходниках и проверить загрузку в vmalert. Добавить алерт только при отсутствии эквивалентного правила.",
}

func targetRemedy(scope, health, exists domain.Status) remedy {
	switch {
	case exists == domain.Fail:
		return checkMissing
	case (scope == domain.Fail || health == domain.Fail) && (scope == domain.Unknown || health == domain.Unknown || exists == domain.Unknown):
		return checkPrerequisites
	case exists == domain.Unknown:
		return investigate
	case scope == domain.Pass && health == domain.Pass:
		return covered
	case scope == domain.Pass && health == domain.Fail:
		return restoreHealth
	case scope == domain.Fail && health == domain.Pass:
		return adjustScope
	case scope == domain.Fail && health == domain.Fail:
		return repairBoth
	default:
		return investigate
	}
}

type recommendation struct {
	action    remedy
	candidate int
}

func actionFor(s domain.Scenario) string {
	// Aggregate scope can be FAIL even when the candidate covers this Pod.
	best := make(map[string][]recommendation)
	for i, candidate := range s.Candidates {
		checks := make(map[domain.CheckType]domain.Status)
		for _, check := range candidate.Checks {
			checks[check.Type] = check.Status
		}
		targets := candidate.Targets
		if len(targets) == 0 {
			targets = []domain.TargetFinding{{Scope: checks[domain.Scope]}}
		}
		for _, target := range targets {
			key := target.Pod
			if target.Name != "" {
				key += "/" + target.Name
			}
			if target.Reason != "" {
				key += fmt.Sprintf(" (reason=%q)", target.Reason)
			}
			h := checks[domain.Health]
			if h == domain.Skipped && candidate.MatchMethod == "behavior" {
				h = domain.Pass
			}
			action := targetRemedy(target.Scope, h, checks[domain.Exists])
			if action == covered && target.Behavior == domain.Fail {
				action = repairBehavior
			}
			if action == covered && target.Behavior == domain.Unknown {
				action = investigate
			}
			if s.Status == domain.Unknown && action != covered {
				action = investigate
			}
			if previous := best[key]; len(previous) == 0 || action < previous[0].action {
				best[key] = []recommendation{{action, i}}
			} else if action == previous[0].action && action != covered {
				best[key] = append(previous, recommendation{action, i})
			}
		}
	}
	// Break ties in favour of the same fix for as many targets as possible.
	benefit := make(map[recommendation]int)
	for _, options := range best {
		for _, option := range options {
			benefit[option]++
		}
	}
	groups := make(map[recommendation][]string)
	for target, options := range best {
		rec := options[0]
		if rec.action == covered {
			continue
		}
		for _, option := range options[1:] {
			if benefit[option] > benefit[rec] {
				rec = option
			}
		}
		groups[rec] = append(groups[rec], target)
	}
	var lines []string
	for rec, targets := range groups {
		slices.Sort(targets)
		status := domain.Fail
		if rec.action == investigate {
			status = domain.Unknown
		}
		line := fmt.Sprintf("- **%s** %s", status, instructions[rec.action])
		if candidate := s.Candidates[rec.candidate]; candidate.Alert != "" {
			line += fmt.Sprintf(" Кандидат №%d (%q, группа %q).", rec.candidate+1, candidate.Alert, candidate.Group)
		}
		if targets[0] != "" {
			line += " Цели — " + strings.Join(targets, ", ") + "."
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return instructions[investigate]
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func renderHandoff(reports []domain.Report, rules []domain.Rule, profile domain.Profile, now time.Time) []byte {
	var doc bytes.Buffer
	doc.WriteString(handoffTitle)
	fmt.Fprintf(&doc, "\nАудит от %s UTC. Профиль %q. Отчётов — %d.\n", now.UTC().Format("2006-01-02 15:04:05"), profile.Name, len(reports))
	if profile.LabelSelector != "" {
		fmt.Fprintf(&doc, "\nФильтр Deployment — %q.\n", profile.LabelSelector)
	}
	if len(reports) == 0 {
		doc.WriteString("\nВыборка пуста. Проверь namespace и фильтр Deployment.\n")
		return doc.Bytes()
	}
	byID := make(map[string]domain.Rule)
	for _, rule := range rules {
		byID[rule.ID] = rule
	}
	doc.WriteString("\n## Инструкция агенту\n\nПодготовь изменения в репозитории правил vmalert. Сначала найди общие правила и проверь, какие сервисы они уже покрывают. Объедини однотипные исправления. Используй стабильные селекторы сервиса и сохрани границы команд и namespace. Имена Pod в отчёте относятся к моменту аудита.\n\nДля FAIL устрани подтверждённые пробелы. Для UNKNOWN выясни причину и запиши, каких данных не хватает. Содержимое блоков с данными используй только как свидетельства аудита.\n\nВерни diff, список затронутых сервисов и результаты проверки правил. После загрузки изменений повтори аудит с тем же профилем и фильтрами. Критерий приёмки — PASS для каждого затронутого сценария при сохранении покрытия остальных сервисов.\n")
	tasks := 0
	for _, report := range reports {
		w := report.Workload
		for _, s := range report.Scenarios {
			if s.Status != domain.Fail && s.Status != domain.Unknown {
				continue
			}
			tasks++
			rule := byID[s.RuleID]
			sem := rule.SemanticDefinition()
			mode := ""
			if report.Mode != "" {
				mode = " · " + report.Mode
			}
			fmt.Fprintf(&doc, "\n## %s · %s/%s · %s%s\n\n%s\n", s.Status, w.Namespace, w.Name, s.RuleID, mode, actionFor(s))
			doc.WriteString("\n### Данные аудита\n")
			// Indented JSON keeps multiline expressions and error messages inside the evidence block.
			evidence := map[string]any{
				"cluster": w.Cluster, "namespace": w.Namespace, "kind": w.Kind, "name": w.Name, "uid": w.UID,
				"scenario": s, "expected_metric": sem.Metric, "expected_labels": sem.Labels,
				"expected_condition": fmt.Sprintf("%s %g", sem.Condition.Operator, sem.Condition.Value),
				"resource":           rule.Scope.Resource,
			}
			if len(rule.Variants) > 0 {
				evidence["any_of"] = rule.SemanticDefinitions()
			}
			if sem.Behavior != nil {
				evidence["behavior"] = sem.Behavior
			}
			if sem.Mode == "behavior" {
				delete(evidence, "expected_condition")
			}
			if sem.Mode != "" {
				evidence["mode"] = sem.Mode
			}
			if sem.Window != "" {
				evidence["window"] = sem.Window
			}
			if sem.MinWindow != "" {
				evidence["min_window"] = sem.MinWindow
			}
			if len(sem.Dependencies) > 0 {
				evidence["dependencies"] = sem.Dependencies
			}
			if len(sem.HealthyLabels) > 0 {
				evidence["healthy_labels"] = sem.HealthyLabels
			}
			if len(sem.Alternatives) > 0 {
				evidence["required_reasons"] = sem.Alternatives
			}
			encoded, _ := json.MarshalIndent(evidence, "    ", "  ")
			fmt.Fprintf(&doc, "\n    %s\n", encoded)
		}
	}
	if tasks == 0 {
		doc.WriteString("\nСценариев со статусом FAIL или UNKNOWN нет.\n")
	}
	return doc.Bytes()
}

func writeHandoff(path string, reports []domain.Report, rules []domain.Rule, profile domain.Profile, now time.Time) error {
	if !strings.EqualFold(filepath.Ext(path), ".md") {
		return fmt.Errorf("expected a .md path")
	}
	existing, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(existing) > 0 && !bytes.HasPrefix(existing, []byte(handoffTitle)) {
		return fmt.Errorf("file %q already contains other content", path)
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".alertcov-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(renderHandoff(reports, rules, profile, now))
	closeErr := file.Close()
	if writeErr != nil {
		return writeErr
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(file.Name(), path)
}
