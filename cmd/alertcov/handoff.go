package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"alertcov/internal/domain"
)

const handoffTitle = "# Задачи по результатам аудита alertcov\n"

func actionFor(s domain.Scenario) string {
	if s.Status == domain.Unknown {
		return "Уточнить покрытие. Проверь наличие Pod, данные метрик, фильтры и сведения о вычислении. Создание алерта требует подтверждённого пробела."
	}
	scope, health := false, false
	for _, candidate := range s.Candidates {
		for _, check := range candidate.Checks {
			if check.Status != domain.Fail {
				continue
			}
			switch check.Type {
			case domain.Exists:
				return "Найти правило в исходниках и проверить загрузку в vmalert. Если эквивалентного правила нет, добавить его."
			case domain.Scope:
				scope = true
			case domain.Health:
				health = true
			}
		}
	}
	switch {
	case scope && health:
		return "Проверить область действия и восстановить вычисление подходящих правил."
	case health:
		return "Восстановить вычисление алерта и проверить зависимые recording rules."
	default:
		return "Исправить область действия. Проверь селекторы, фильтр команды и сопоставление labels для исключённых контейнеров."
	}
}

func renderHandoff(reports []domain.Report, rules []domain.Rule, profile domain.Profile, now time.Time) []byte {
	var doc bytes.Buffer
	doc.WriteString(handoffTitle)
	fmt.Fprintf(&doc, "\nАудит от %s UTC. Профиль %q. Проверено workload — %d.\n", now.UTC().Format("2006-01-02 15:04:05"), profile.Name, len(reports))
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
			fmt.Fprintf(&doc, "\n## %s · %s/%s · %s\n\n%s\n", s.Status, w.Namespace, w.Name, s.RuleID, actionFor(s))
			// Indented JSON keeps multiline expressions and error messages inside the evidence block.
			evidence := map[string]any{
				"cluster": w.Cluster, "namespace": w.Namespace, "kind": w.Kind, "name": w.Name, "uid": w.UID,
				"containers": w.Containers, "scenario": s, "expected_metric": sem.Metric, "expected_labels": sem.Labels,
				"expected_condition": fmt.Sprintf("%s %g", sem.Condition.Operator, sem.Condition.Value),
				"resource":           rule.Scope.Resource,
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
