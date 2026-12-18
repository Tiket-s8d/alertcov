# Alerting Coverage Auditor

Go CLI для аудита покрытия Kubernetes Deployment правилами алертинга vmalert. Первый сценарий — `kubernetes.crashloop`.

## Каталог обязательных алертов для Pod

Целевой набор для Pod долгоживущих сервисов Kubernetes и принадлежащих им контейнеров. Каждый сценарий должен покрываться действующим алертом с проверяемой областью действия и здоровым вычислением. Пороговые интервалы предстоит уточнить под профили сервисов.

| Сценарий | Уровень | Условие отказа | Реализация |
| --- | --- | --- | --- |
| `kubernetes.crashloop` | Container | Контейнер вошёл в CrashLoopBackOff | Готово |
| `kubernetes.oomkilled` | Container | Контейнер недавно завершён из-за нехватки памяти (OOMKilled) | План |
| `kubernetes.frequent_restarts` | Container | Количество перезапусков превышает порог за заданное время | План |
| `kubernetes.image_pull_failed` | Container | Ошибка загрузки образа (ErrImagePull / ImagePullBackOff) сохраняется | План |
| `kubernetes.container_start_failed` | Container | Контейнер не запускается из-за ошибки создания или конфигурации | План |
| `kubernetes.pod_not_ready` | Pod | Pod длительное время не готов принимать трафик | План |
| `kubernetes.pod_pending` | Pod | Pod длительное время остаётся в Pending | План |
| `kubernetes.pod_unschedulable` | Pod | Планировщик не может назначить Pod на Node | План |
| `kubernetes.init_container_failed` | Init container | Init-контейнер падает или блокирует запуск Pod | План |
| `kubernetes.pod_terminating` | Pod | Удаление Pod не завершается за допустимое время | План |
| `kubernetes.pod_failed` | Pod | Pod перешёл в Failed, включая случаи eviction | План |

Источники для определения состояний и построения MetricsQL-условий — [Pod Lifecycle](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/) и [каталог метрик Pod в kube-state-metrics](https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/workload/pod-metrics.md).

Для OOMKilled потребуется учитывать время последнего завершения, чтобы старый инцидент не создавал бесконечный алерт. Для Pending, NotReady и других длительных состояний потребуется учитывать допустимое время старта и штатные переходы жизненного цикла. Проверки init-контейнеров и завершённых либо удаляемых Pod потребуют расширения текущего Kubernetes Provider.

Для профилей отдельных сервисов можно предусмотреть дополнительные сценарии деградации по CPU, памяти и ephemeral storage. Неприменимый к конкретному сервису сценарий получает SKIPPED. В текущий расчёт Coverage входит только реализованный сценарий `kubernetes.crashloop`.

## Запуск

Требования — Go 1.24.4 или новее, доступ к Kubernetes API, vmalert и VictoriaMetrics. Работает с обычным kubeconfig и текущим контекстом. У Kubernetes-учётной записи должны быть права `list` на Deployments, ReplicaSets и Pods в проверяемых namespace.

Выполнять команды из каталога проекта.

```sh
go mod download
go test ./...
go build -o alertcov ./cmd/alertcov
go run ./cmd/alertcov validate
```

Пример аудита для отдельного namespace:

```sh
go run ./cmd/alertcov audit --namespace production --vmalert http://localhost:8880 --vm http://localhost:8428 --details
```

Если VictoriaMetrics работает в cluster-режиме, передайте URL выбранного tenant, например `http://vmselect:8481/select/0/prometheus`. URL обоих сервисов можно использовать через port-forward или API proxy.

Для JSON добавьте `--format json`. Без `--namespace` проверяются все namespace. Для отдельного kubeconfig используйте `--kubeconfig path`.

Чтобы проверять только нужные Deployment, укажите `label_selector` в файле профиля `profiles/kubernetes-deployment.yaml`:

```yaml
name: kubernetes-deployment
label_selector: "team=payments,environment=production"
rules:
  - kubernetes.crashloop
```

Используется стандартный синтаксис Kubernetes label selector, включая `team in (payments,orders)` и `alerting-enabled`. Селектор применяется к `metadata.labels` Deployment вместе с фильтром namespace. Принадлежащие Deployment ReplicaSet и Pod находятся по ownerReferences. При пустом или отсутствующем поле проверяются все Deployment выбранного namespace. Команда `validate` проверяет синтаксис селектора.

Если API защищены bearer-токенами, задайте переменные окружения `ALERTCOV_VMALERT_TOKEN` и `ALERTCOV_VM_TOKEN`.

По умолчанию предполагается, что выбранные vmalert и VictoriaMetrics относятся к тому же единственному кластеру и tenant, что и kubeconfig. Для общего datasource можно указать `--cluster prod --cluster-label cluster`, если эти labels используются в метриках. Адрес VictoriaMetrics должен соответствовать datasource проверяемого vmalert, включая tenant и фильтры доступа.

## Передача задач другому агенту

Добавьте к обычной команде аудита флаг `--handoff alert-tasks.md`. CLI сохранит задания в Markdown и выведет таблицу или JSON в терминал.

```sh
./alertcov audit --namespace production --vmalert http://localhost:8880 --vm http://localhost:8428 --handoff alert-tasks.md
```

Передайте файл агенту с доступом к исходникам правил vmalert. Для каждого FAIL он получит задачу проверить загрузку правила, исправить область действия или восстановить вычисление. UNKNOWN требует диагностики. В файле есть ожидаемая метрика, условие, Pod и контейнеры, выражения кандидатов и причины статусов. Задания охватывают только проверенные сценарии профиля.

Повторный успешный аудит обновляет файл по тому же пути. При ошибке запуска предыдущий файл может остаться на диске. Проверяйте дату отчёта. Команда аудита только читает инфраструктуру и записывает файл локально.

## Доменная модель

| Сущность | Назначение |
| --- | --- |
| Workload | Кластер, namespace, имя, UID, Deployment и принадлежащие ему активные контейнеры |
| Rule | Обязательный сценарий отказа, механизм сопоставления, уровень ресурса, набор проверок |
| Profile | Именованный список обязательных сценариев |
| Alert | Загруженное правило vmalert с выражением и сведениями о вычислении |
| Candidate | Конкретный алерт и результаты Exists, Scope, Health |
| Scenario | Итог по всем обязательным контейнерам |
| Coverage | Количество сценариев по статусам и процент подтверждённого покрытия |

Принадлежность Pod к Deployment устанавливается по UID цепочки Pod → ReplicaSet → Deployment через controller ownerReferences. Учитываются регулярные контейнеры в активных Pod.

## Формат YAML

`rules/kubernetes.crashloop.yaml` описывает сценарий.

```yaml
id: kubernetes.crashloop
name: Pod CrashLoopBackOff
severity: critical
semantic:
  metric: kube_pod_container_status_waiting_reason
  labels:
    reason: CrashLoopBackOff
  condition:
    operator: ">"
    value: 0
match:
  expression: true
  alert_names:
    - KubePodCrashLooping
    - PodCrashLooping
  labels:
    coverage_rule: kubernetes.crashloop
scope:
  resource: container
checks:
  - type: alert_exists
  - type: alert_scope
  - type: alert_health
```

Блок `semantic` задаёт исходную метрику, labels состояния отказа и логическое условие. В текущей версии рассматриваются двоичные метрики (0 — нормальное состояние, 1 — отказ). Условие должно различать именно эти значения. Старые YAML с `match.expression: true` и без блока `semantic` автоматически используют исходное определение CrashLoopBackOff.

Анализатор распознаёт сценарий по AST MetricsQL с учётом метрики, фильтров, сравнений и преобразований. Имя и labels остаются дополнительными способами сопоставления для существующих правил. Поле `match_method` в JSON показывает источник совпадения: `expression`, `recording_rule`, `name`, `labels` или `expression_hint`. Последний означает, что выражение содержит подходящий селектор, но его полную семантику пока нельзя подтвердить. В этом случае Exists и Scope получают UNKNOWN при отсутствии явного совпадения по имени или labels. Идентификатор соответствует имени файла без расширения.

`profiles/kubernetes-deployment.yaml` объединяет сценарии:

```yaml
name: kubernetes-deployment
rules:
  - kubernetes.crashloop
```

Загрузчик проверяет структуру YAML, неизвестные поля, повторения ID и обязательные проверки. В текущей версии исполняется только сценарий CrashLoopBackOff. Добавление других сценариев требует реализации соответствующего анализатора.

## Семантика проверок

1. **Exists** — совпадающий алерт найден в загруженных правилах vmalert.
2. **Scope** — AST MetricsQL подтверждает включение каждого активного регулярного контейнера. Анализируются равенства, отрицания, регулярные выражения и OR-группы селекторов.
3. **Health** — последнее успешное вычисление алерта и известных recording rules по цепочке находится в интервале `2 × group.interval + 30s`, timestamp и интервал присутствуют.

Поддерживаются прямые выражения вида:

```promql
kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"} > 0
max_over_time(kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"}[5m]) >= 1
max by (namespace, pod) (kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"}) >= 1
sum by (namespace, pod) (kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"}) > 0
```

Сравнения проверяются по значениям 0 и 1. Например, `> 0`, `>= 1`, `== 1`, `!= 0`, `0 < metric` эквивалентны для двоичной метрики. Для суммы также учитывается возможность значения больше единицы. Агрегации `max` и `sum` с `by(namespace,pod,...)` сохраняют идентичность Pod; агрегации с limit или без этих labels возвращают UNKNOWN. Если селектор содержит неизвестные labels, выполняется instant query исходной метрики в VictoriaMetrics. Найденные реальные labels могут подтвердить совпадение. При отсутствии данных сохраняется UNKNOWN.

### Recording rules

Загружаются из того же GET `/api/v1/rules`. Например:

```yaml
- record: pod:crashloop:max
  expr: max by (namespace, pod) (kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"})

- alert: ContainerProblem
  expr: pod:crashloop:max > 0
```

Анализатор прослеживает цепочку до исходной метрики, учитывает селекторы на сохранённых labels и проверяет состояние вычисления всех раскрытых recording rules. В JSON и подробном отчёте выводятся их имена. При неоднозначной ссылке, цикле, потере необходимого label или неподдерживаемом преобразовании подтверждение покрытия недоступно. Recording rules с произвольными изменениями labels пока не раскрываются.

### Фильтрация алерта по команде Pod

Поддерживается условие вида:

```promql
max_over_time(kube_pod_container_status_waiting_reason{reason="CrashLoopBackOff"}[5m]) >= 1
and on(namespace, pod)
kube_pod_labels{label_kth_pro_devops_team="money-transfers"} == 1
```

Анализатор проверяет исходный сценарий и отдельно запрашивает `kube_pod_labels` для проверяемых Pod. Совпадение labels даёт PASS, подтверждённое несовпадение — FAIL; отсутствие метрики, ошибка запроса или неоднозначное совпадение с одноимённым Pod из другого namespace — UNKNOWN. История CrashLoopBackOff для получения labels не требуется. Поддерживаются `on(pod)` и `on(namespace,pod)`; второй вариант исключает совпадения Pod с одинаковым именем из разных namespace. Фильтрация также поддерживается внутри агрегации, сохраняющей namespace и pod. Метрики labels должны экспортироваться kube-state-metrics и быть доступны тому же datasource.

Если все контейнеры покрыты хотя бы одним здоровым подходящим алертом, сценарий PASS. Несколько алертов могут совместно покрыть разные контейнеры. Если хотя бы один контейнер доказанно исключён всеми доступными кандидатами или кандидаты нездоровы, результат FAIL. Если исключение не доказано, но подтверждения нет, результат UNKNOWN. Для Deployment с желаемыми нулевыми репликами без активных Pod применяется SKIPPED; для ненулевого deployment без Pod — UNKNOWN.

Coverage = PASS / (PASS + FAIL + UNKNOWN) × 100. При нулевом знаменателе процент недоступен (N/A в таблице, null в JSON).

## Границы реализации

- Поддерживается один источник vmalert с одним соответствующим VM datasource.
- Аудит относится к обнаруженным активным регулярным контейнерам, включая действующие старые ReplicaSet при rollout. Init и ephemeral containers пока вне области.
- Для `and` анализатор обнаруживает доказуемую несовместимость labels двух агрегированных векторов. Например, `sum by(namespace)(...{namespace=~"ns1|ns2"}) > 0 and count(...) > 0` даёт FAIL при стандартном сопоставлении. При `on()` или `ignoring(namespace)` такая несовместимость не доказана. Совпадение через `kube_pod_labels` с ключом pod поддерживается отдельно.
- Остальные join, неоднозначные или неподдерживаемые recording rules, сложные агрегации, bool-сравнения, offset и сложные rollup дают UNKNOWN для обнаруженных кандидатов.
- При недоступном Kubernetes или vmalert аудит завершается ошибкой с кодом 1. Ошибка дополнительного запроса VM приводит к UNKNOWN по затронутым контейнерам.
- Успешный аудит возвращает код 0 независимо от процента покрытия. Отчёт содержит статусы для дальнейшей обработки.
- Проверяется конфигурация и последнее вычисление. Фактическое срабатывание при отказе остаётся вне первой версии.

## Структура

- `internal/domain` — независимые доменные модели и расчёт покрытия.
- `internal/catalog` — загрузка и проверка YAML.
- `internal/provider` — Kubernetes, vmalert и VictoriaMetrics.
- `internal/engine` — сопоставление, анализ AST, статус здоровья, агрегация.
- `cmd/alertcov` — CLI и отчёты.
