# Alerting Coverage Auditor

Go CLI для аудита правил vmalert, покрывающих Kubernetes Deployment. Базовый профиль проверяет CrashLoopBackOff. Расширенный профиль проверяет 11 сценариев.

## Каталог алертов для Pod

Выберите профиль [kubernetes-full.yaml](profiles/kubernetes-full.yaml) для аудита всего каталога. По умолчанию используется [kubernetes-deployment.yaml](profiles/kubernetes-deployment.yaml) с одним сценарием. У каждого профиля собственный `label_selector`.

```sh
./alertcov validate --profile profiles/kubernetes-full.yaml
./alertcov audit --profile profiles/kubernetes-full.yaml --namespace production \
  --vmalert http://localhost:8880 --vm http://localhost:8428 \
  --details --stats --handoff alert-tasks.md
```

| Сценарий | Область | Что должно обнаруживать правило |
| --- | --- | --- |
| [CrashLoopBackOff](rules/kubernetes.crashloop.yaml) | Контейнер | Ожидание с причиной CrashLoopBackOff |
| [OOMKilled](rules/kubernetes.oomkilled.yaml) | Контейнер | Последнее завершение по OOMKilled за 15 минут или рост счётчика OOM за 5, 10 либо 15 минут |
| [Частые перезапуски](rules/kubernetes.frequent_restarts.yaml) | Контейнер | Как минимум 3 перезапуска за 15 минут |
| [Загрузка образа](rules/kubernetes.image_pull_failed.yaml) | Контейнер | ErrImagePull и ImagePullBackOff |
| [Ошибка запуска](rules/kubernetes.container_start_failed.yaml) | Контейнер | CreateContainerConfigError и CreateContainerError |
| [NotReady](rules/kubernetes.pod_not_ready.yaml) | Pod | Условие Ready имеет значение false |
| [Pending](rules/kubernetes.pod_pending.yaml) | Pod | Фаза Pending |
| [Unschedulable](rules/kubernetes.pod_unschedulable.yaml) | Pod | Планировщик не может назначить Pod на узел |
| [Ошибка инициализации](rules/kubernetes.init_container_failed.yaml) | Init-контейнер | CrashLoopBackOff, ImagePullBackOff и CreateContainerConfigError |
| [Зависшее удаление](rules/kubernetes.pod_terminating.yaml) | Pod | С момента запроса на удаление прошло больше 900 секунд |
| [Failed](rules/kubernetes.pod_failed.yaml) | Pod | Фаза Failed |

Пороги задаются в [YAML-правилах](rules). Если указано несколько обязательных причин в `semantic.reasons`, каждая должна быть покрыта хотя бы одним здоровым алертом. Вместе они дают один сценарий. Для Pod без init-контейнеров сценарий инициализации получает SKIPPED.

Состояния и метрики описаны в [Pod Lifecycle](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/) и [каталоге kube-state-metrics](https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/workload/pod-metrics.md).

## Запуск

Требования — Go 1.24.4 или новее, доступ к Kubernetes API, vmalert и VictoriaMetrics. Работает с обычным kubeconfig и текущим контекстом. У Kubernetes-учётной записи должны быть права `list` на Deployments, ReplicaSets и Pods в проверяемых namespace.

Для сверки меток нод нужно кластерное право `list` на `nodes`. Если хотя бы один выбранный Pod назначен на ноду, аудитор один раз читает `GET /api/v1/nodes`. При отказе Kubernetes CLI пишет предупреждение в stderr и продолжает проверку по доступным данным Pod и VictoriaMetrics.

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

Принадлежность Pod к Deployment устанавливается по UID цепочки Pod → ReplicaSet → Deployment через controller ownerReferences. В зависимости от scope проверяются обычные контейнеры, init-контейнеры или Pod. Для Failed и Terminating учитываются активные Pod и соответствующие завершённые либо удаляемые Pod, доступные в момент аудита.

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
scope:
  resource: container
checks:
  - type: alert_exists
  - type: alert_scope
  - type: alert_health
```

Блок `semantic` задаёт метрику, labels и условие. Режим `binary` по умолчанию проверяет различение значений 0 и 1. В прежних правилах CrashLoopBackOff без блока `semantic` действует исходное определение сценария.

Поле `semantic_alternatives` содержит список дополнительных вариантов в том же формате, что и `semantic`. Для каждого контейнера достаточно одного варианта с успешными Exists, Scope и Health. Все варианты вместе дают один сценарий. Если задан список обязательных `reasons`, он должен совпадать у всех вариантов.

В [правиле OOMKilled](rules/kubernetes.oomkilled.yaml) заданы три условия для `container_oom_events_total`. Для каждого доступны окна 5, 10 и 15 минут. YAML-якоря позволяют добавить окно одной строкой, например `- {<<: *increase, window: 20m}`. Простое сравнение накопленного счётчика с нулём даёт UNKNOWN, поскольку событие могло произойти давно.

Анализатор сверяет операцию, порог и длительность окна с каждым вариантом правила. Для `increase` и `rate` он также раскрывает recording rules, которые вычисляют прирост или скорость по исходному счётчику. Полный профиль распознаёт следующие формы выражений.

```promql
increase(container_oom_events_total[5m]) > 0
increase(container_oom_events_total{container!="",container!="POD"}[10m]) >= 1
rate(container_oom_events_total[15m]) > 0
sum by (namespace, pod) (increase(container_oom_events_total[15m])) > 0

increase(kube_pod_container_status_restarts_total[15m]) >= 3

(kube_pod_container_status_last_terminated_reason{reason="OOMKilled"} > 0)
and on(namespace,pod,container)
(time() - kube_pod_container_status_last_terminated_timestamp < 900)

time() - kube_pod_deletion_timestamp > 900
```

Литеральное регулярное выражение в `__name__` распознаётся как точное имя метрики. Когда шаблон может выбрать несколько метрик, совпадение требует дополнительной проверки.

Анализатор разбирает выражение PromQL/MetricsQL в синтаксическое дерево и проверяет метрику, фильтры, преобразования и сравнения. Имя алерта и его выходные метки, включая `coverage_rule`, не влияют на статус. Блок `match` в старых YAML принимается для совместимости и игнорируется при подборе алертов. Селекторы внутри запроса, включая `reason`, `namespace` и `owner`, участвуют в проверке.

В JSON `match_method` принимает значение `expression` для прямого совпадения или `recording_rule` для раскрытого правила записи. Если найдена подходящая метрика, но условие подтвердить нельзя, метод `expression_hint` даёт UNKNOWN на этапе Exists. Например, `up == 0` с меткой `coverage_rule: kubernetes.oomkilled` при отсутствии других алертов даёт FAIL, а `increase(container_oom_events_total[5m]) > 0` проходит Exists без меток алерта. В `--details` видны исходное выражение и подтверждённый критерий.

`profiles/kubernetes-deployment.yaml` объединяет сценарии:

```yaml
name: kubernetes-deployment
rules:
  - kubernetes.crashloop
```

Для нового сценария с поддерживаемой семантикой добавьте YAML в каталог и его ID в профиль. Команда `validate` проверяет ссылки, поля, режим, окно, порог и обязательные проверки.

## Семантика проверок

1. **Exists** — выражение загруженного правила vmalert соответствует одному из условий сценария.
2. **Scope** — анализатор проверяет применимость к каждой требуемой цели с учётом фильтров, регулярных выражений и OR-групп.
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

### Диагностика меток Pod и Node

Флаг `--details` показывает условия по каждому Pod и контейнеру. Значение `owner` для сверки берётся из `metadata.labels.owner` конкретного Pod. Если kube-state-metrics экспортирует эту метку как `label_owner`, фильтр по владельцу Pod можно записать так.

```promql
increase(container_oom_events_total{container!="",container!="POD"}[5m]) > 0
and on(namespace,pod) kube_pod_labels{label_owner="team"} == 1
```

Для `and on(instance) node_labels{owner="team"}` соединение выполняется по `instance`. Несколько Pod на одной ноде могут иметь общий `instance` и разных владельцев. Если фильтр проходит в VictoriaMetrics, но значение `owner` расходится с меткой Pod, аудитор показывает UNKNOWN. Пример отчёта при несовпадении с фильтром в самой метрике

```text
FAIL api-b/app node=worker-b
  PASS and on(instance) node_labels — instance="10.0.0.2:10250", Pod hostIP="10.0.0.2"
  FAIL node_labels{owner="team"} — actual="other", Kubernetes Pod owner="other"
```

В JSON эти данные находятся в `scenarios[].candidates[].targets[].node` и `conditions`. В отчёт попадают только проверяемые метки Pod и Node. Если все правила исключены статическими селекторами, аудитор показывает пример исключающего условия.

Аудитор определяет ноду по `spec.nodeName` и сверяет значения из VictoriaMetrics с метками соответствующего объекта Kubernetes. В `kube_pod_labels` и `kube_node_labels` метка `example.org/team-name` сопоставляется с `label_example_org_team_name`. Для `pod_labels` и `node_labels` также поддерживаются исходные имена меток. При неоднозначном преобразовании имени аудитор использует данные метрики.

`FAIL` означает, что доступные серии исключают цель. Если метрика проходит фильтр, но значение противоречит известной метке Kubernetes, результат `UNKNOWN`. Отсутствие серии или ключа соединения также даёт `UNKNOWN`. Для `on(instance)` аудитор проверяет реальное значение `instance` с обеих сторон и показывает `hostIP` для диагностики.

### Фильтры по instance, node и namespace

Аудитор читает ключи из `and on(...)`. Справа поддерживаются прямой селектор одной метрики и селектор со сравнением `== 1`. Можно указать несколько ключей или последовательно применить несколько фильтров.

```promql
increase(container_oom_events_total[5m]) > 0
and on(instance) node_labels{owner="teamname"}
```

```promql
increase(container_oom_events_total[15m]) > 0
and on(node) kube_node_labels{label_team="payments"} == 1
and on(namespace) kube_namespace_labels{label_env="prod"} == 1
```

Для `on(namespace)` достаточно namespace из Kubernetes и данных правой метрики. Для `instance` и `node` нужны текущие labels исходной серии контейнера в VictoriaMetrics. Значение счётчика может быть нулевым. Если агрегация слева удаляет ключ, подходящая серия отсутствует или запрос завершился ошибкой, Scope получает UNKNOWN. Когда для ключа найдены данные и фильтр исключает все подходящие серии, Scope получает FAIL. В цепочке фильтров все условия должны выполняться для одной исходной серии.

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
- Аудит использует снимок Kubernetes. Удалённые ранее Pod и ephemeral containers вне области. Для двоичных сценариев проверяется условие, длительность `for` пока не оценивается.
- Для `and` анализатор обнаруживает доказуемую несовместимость labels двух агрегированных векторов. Например, `sum by(namespace)(...{namespace=~"ns1|ns2"}) > 0 and count(...) > 0` даёт FAIL при стандартном сопоставлении. При `on()` или `ignoring(namespace)` такая несовместимость не доказана. Совпадение через `kube_pod_labels` с ключом pod поддерживается отдельно.
- Остальные join, неоднозначные или неподдерживаемые recording rules, сложные агрегации, bool-сравнения, offset и сложные rollup дают UNKNOWN для обнаруженных кандидатов.
- При ошибке Kubernetes или неполном ответе vmalert CLI возвращает код 1. Ошибка дополнительного запроса VM даёт UNKNOWN для затронутых целей.
- `--namespace` ограничивает выборку Kubernetes. Перед запросами в VictoriaMetrics аудитор исключает из отчёта алерты, чьи селекторы явно исключают все цели Deployment. Учитываются `=`, `!=`, `=~` и `!~` для namespace, pod, container и других известных labels. Для фильтрации по кластеру задайте `--cluster` и `--cluster-label`. Общие правила, частичные совпадения и кандидаты с неизвестными labels остаются для проверки Scope. Если все кандидаты исключены, сценарий получает FAIL с причиной `all matching alerts exclude this workload`.
- `--workers` задаёт число параллельных проверок Deployment (по умолчанию 4, допустимо 1–64). CLI группирует Pod одного Deployment и отправляет каждый запрос VictoriaMetrics заново с `nocache=1`. `--stats` выводит длительность, число запросов VM и ошибки в stderr.
- Успешный аудит возвращает код 0 независимо от процента покрытия. Отчёт содержит статусы для дальнейшей обработки.
- Проверяется конфигурация и последнее вычисление. Фактическое срабатывание при отказе остаётся вне первой версии.

## Структура

- `internal/domain` — независимые доменные модели и расчёт покрытия.
- `internal/catalog` — загрузка и проверка YAML.
- `internal/provider` — Kubernetes, vmalert и VictoriaMetrics.
- `internal/engine` — сопоставление, анализ AST, статус здоровья, агрегация.
- `cmd/alertcov` — CLI и отчёты.
