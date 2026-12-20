# Alerting Coverage Auditor

Go CLI для аудита правил vmalert, покрывающих Kubernetes Deployment. Базовый профиль проверяет CrashLoopBackOff. Расширенный профиль проверяет 11 сценариев.

## Проверка поведения через vmalert-tool

| Режим `audit` | Что показывает |
| --- | --- |
| `--mode static` | Быстрая проверка выражения, области действия и здоровья. Включена по умолчанию. |
| `--mode behavioral` | Аудит загруженных алертов с испытанием на синтетических данных. В рабочей инфраструктуре выполняются только запросы чтения. |
| `--mode full` | Две отдельные оценки для каждого Deployment. В JSON возвращаются две записи с разными `mode`. |

Статический анализатор может не распознать преобразование единиц, например `rate(container_oom_events_total[5m]) * 60 > 0`. Поведенческая проверка самостоятельно находит кандидатов по входным метрикам и зависимостям. Исходное выражение исполняет [vmalert-tool unittest](https://docs.victoriametrics.com/victoriametrics/vmalert-tool/) в локальной VictoriaMetrics. Чтобы проверить новый вариант записи выражения, менять Go-код не нужно, если известны его входные данные.

### Установка на macOS

Для режимов `behavioral` и `full` установите `vmalert-tool` из [vmutils v1.158.0](https://github.com/VictoriaMetrics/VictoriaMetrics/releases/tag/v1.158.0). Если исполняемый файл с таким именем есть в `PATH`, параметр `--vmalert-tool` можно опустить. Команды ниже используют временный каталог и сверяют SHA-256 архива для Apple Silicon или Intel.

```sh
git pull
go build -o alertcov ./cmd/alertcov

VM_DIR="$(mktemp -d)"
case "$(uname -m)" in
  arm64) ARCH=arm64; SHA=e699be2f47038eb84fae86b44e00a74132e7cddbc85656c87cf5d4ac70865438 ;;
  x86_64) ARCH=amd64; SHA=b2c5a5638d76b5be0c47463366655f40cfdada4a5af4642c58982675e0ae8227 ;;
esac
curl -fL "https://github.com/VictoriaMetrics/VictoriaMetrics/releases/download/v1.158.0/vmutils-darwin-${ARCH}-v1.158.0.tar.gz" -o "$VM_DIR/vmutils.tar.gz" &&
  echo "$SHA  $VM_DIR/vmutils.tar.gz" | shasum -a 256 -c - &&
  tar -xzf "$VM_DIR/vmutils.tar.gz" -C "$VM_DIR"
VM_TOOL="$(find "$VM_DIR" -type f -name 'vmalert-tool*' | head -n 1)"
"$VM_TOOL" unittest --help
```

### Проверить все 11 сценариев без кластера

```sh
./alertcov audit --mode behavioral \
  --profile profiles/kubernetes-full.yaml \
  --rule-file examples/alerts.yaml \
  --vmalert-tool "$VM_TOOL" --details --stats
```

Для [демонстрационных алертов](examples/alerts.yaml) ожидается `11 PASS`. Строка `behavioral-offline` относится к синтетической цели `test/worker-1` с контейнерами `app` и `init`. `alert_health` пропускается. Подключений к Kubernetes, рабочим vmalert и VictoriaMetrics нет. Файл `--rule-file` поддерживает формат `groups` с `name`, `interval` и `rules`. Для правил доступны `alert` или `record`, `expr`, `labels` и для алертов `for`, `keep_firing_for` и `annotations`. Аннотации не проверяются. Иные настройки групп отклоняются.

Для своего файла можно передать `--namespace production` и `--fixture examples/target.yaml`. В [описании тестовой цели](examples/target.yaml) указываются Pod, контейнеры, дополнительные метки исходной серии и метки правых частей соединений. Если данные ограничивающего фильтра неизвестны, результат может быть UNKNOWN.

### Проверить загруженные алерты

```sh
./alertcov audit --mode full \
  --profile profiles/kubernetes-full.yaml --namespace production \
  --vmalert http://localhost:8880 --vm http://localhost:8428 \
  --vmalert-tool "$VM_TOOL" --timeout 15m --details --stats
```

Применяются те же параметры kubeconfig, фильтра Deployment, кластера и авторизации, что и для статического аудита. В этом режиме для PASS также необходимы свежие успешные вычисления алерта и зависимых recording rules. Каждый тест запускается отдельным процессом для конкретной цели и причины. На больших выборках ограничьте namespace или `label_selector` и подберите `--timeout` и `--workers`. По умолчанию общий лимит составляет 2 минуты, на отдельный процесс отводится до 45 секунд.

### Что проверяет сценарий

Все 11 правил задают в YAML порядок проверок, входные метрики и ожидаемое поведение алерта. В каждой ветке `detect.any_of` можно указать собственные `dependencies` и `behavior`. Имена этапов произвольные. Аудитор показывает их в `--details` и `targets[].conditions`.

В [примере с очередью](examples/queue-depth.yaml) глубина очереди сначала равна порогу, затем превышает его и возвращается к норме. На последнем этапе очередь растёт только у соседнего Pod.

```yaml
behavior:
  phases:
    - {name: healthy,  after: 16m, expect: inactive, scope: all}
    - {name: failure,  after: 5m,  expect: firing,   within: true}
    - {name: recovery, after: 20m, expect: inactive, scope: all, keep_firing: true}
    - {name: neighbor, after: 5m,  expect: inactive, within: true}
  series:
    - values:      [100, 101, 100, 100]
      peer_values: [100, 100, 100, 101]
```

```sh
./alertcov audit --mode behavioral --rules examples --profile examples/profile.yaml \
  --rule-file examples/queue-alerts.yaml --vmalert-tool "$VM_TOOL" --details
```

| Поле | Как оно работает |
| --- | --- |
| `phases[].after` | Время от начала этапа до проверки, например `0s` или `5m`. Значение `for` берёт выдержку из самого алерта. Следующий этап начинается через один интервал вычисления после проверки. |
| `expect` | `firing` требует активного алерта, `inactive` требует отсутствия состояния firing. В каждом сценарии нужны оба вида проверки. |
| `within: true` | Проверить весь этап до указанного срока включительно. Для `firing` достаточно одного срабатывания, для `inactive` нельзя сработать ни разу. По умолчанию проверяется одна точка на первом вычислении по истечении `after`. |
| `keep_firing: true` | Прибавить к сроку `keep_firing_for` из алерта. Полезно при восстановлении. |
| `scope` | По умолчанию `target` проверяет `namespace` и `pod` цели. Значение `all` проверяет все экземпляры этого алерта в тесте. |
| `series[].metric` | Без имени или с `$source` используется метрика ветки и её метки. Чтобы подать дополнительный сигнал, укажите имя метрики. Поле `labels` задаёт метки конкретной серии, например `{reason: Error}`. |
| `values` и `peer_values` | Ровно одно значение на этап. `values` задаёт данные цели, необязательное `peer_values` добавляет соседний Pod. Значение числа сохраняется весь этап. |
| `hold` и `stale` | `hold` повторяет предыдущий отсчёт и недопустим в начале. `stale` означает, что серия перестала поступать. |
| `start` и `now` | Время начала этапа и время текущего отсчёта в секундах Unix. Допускается смещение, например `start-901s` или `now-5m`. |

Для контейнерных правил аудитор моделирует событие по очереди для каждого контейнера. Алерт может агрегировать до Pod. Группировка только по namespace не подтверждает покрытие конкретного Pod.

### Зависимости между метриками

Каждая запись `dependencies` обязательна. Внутри группы достаточно одного варианта `any_of`. В статическом режиме `on` задаёт ключи `and on(...)`, которые должны сохраниться после агрегации. `function` принимает `raw`, `binary`, `age` или функцию одного диапазона, например `increase`. Для диапазона обязательно точное `window`. Метки `labels` ограничивают выбор серии.

В поведенческом режиме аудитор ищет входы в исходном выражении и цепочке recording rules. Отсутствие всех метрик обязательной группы даёт `FAIL`. Для каждой возможной входной метрики нужны данные в `behavior.series`. Оригинальное выражение исполняет `vmalert-tool`. Чтобы проверить важность каждого условия, добавляйте этапы, на которых меняется только один сигнал.

Тесты выполняются в отдельном временном каталоге. Поддерживаются однозначные цепочки recording rules и фильтры `and on(...)` с прямой метрикой или сравнением `== 1`. Неизвестные входы без данных, циклы, неоднозначности и ошибки инструмента дают `UNKNOWN`. Без `behavior` поведенческая проверка не подтверждает покрытие. Без `condition` и `functions` можно описать только поведенческий тест.

`PASS` подтверждает прохождение заданных этапов. Точное совпадение порогов, окон и ключей соединения проверяет статический режим. Для обеих оценок используйте `--mode full`. Доставка уведомлений, реальные интервалы сбора и временные смещения групп в тест не входят.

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
| [OOMKilled](rules/kubernetes.oomkilled.yaml) | Контейнер | Последнее завершение по OOMKilled за 15 минут или рост счётчика OOM за окно от 1 до 15 минут |
| [Частые перезапуски](rules/kubernetes.frequent_restarts.yaml) | Контейнер | Как минимум 3 перезапуска за 15 минут |
| [Загрузка образа](rules/kubernetes.image_pull_failed.yaml) | Контейнер | ErrImagePull и ImagePullBackOff |
| [Ошибка запуска](rules/kubernetes.container_start_failed.yaml) | Контейнер | CreateContainerConfigError и CreateContainerError |
| [NotReady](rules/kubernetes.pod_not_ready.yaml) | Pod | Условие Ready имеет значение false |
| [Pending](rules/kubernetes.pod_pending.yaml) | Pod | Фаза Pending |
| [Unschedulable](rules/kubernetes.pod_unschedulable.yaml) | Pod | Планировщик не может назначить Pod на узел |
| [Ошибка инициализации](rules/kubernetes.init_container_failed.yaml) | Init-контейнер | CrashLoopBackOff, ImagePullBackOff и CreateContainerConfigError |
| [Зависшее удаление](rules/kubernetes.pod_terminating.yaml) | Pod | С момента запроса на удаление прошло больше 900 секунд |
| [Failed](rules/kubernetes.pod_failed.yaml) | Pod | Фаза Failed |

Пороги задаются в [YAML-правилах](rules). Если указано несколько обязательных причин в `reasons`, каждая должна быть покрыта хотя бы одним здоровым алертом. Вместе они дают один сценарий. Для Pod без init-контейнеров сценарий инициализации получает SKIPPED.

Состояния и метрики описаны в [Pod Lifecycle](https://kubernetes.io/docs/concepts/workloads/pods/pod-lifecycle/) и [каталоге kube-state-metrics](https://github.com/kubernetes/kube-state-metrics/blob/main/docs/metrics/workload/pod-metrics.md).

## Запуск

Для сборки нужен Go 1.24.4 или новее. Команды `validate` и `simulate` работают локально. Для `audit` без `--rule-file` нужен доступ к Kubernetes API, vmalert и VictoriaMetrics. Используются обычный kubeconfig и текущий контекст. У Kubernetes-учётной записи должны быть права `list` на Deployments, ReplicaSets и Pods в проверяемых namespace.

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

## Как добавить проверку через YAML

1. Создайте файл `rules/<id>.yaml`. Имя файла до `.yaml` должно совпадать с полем `id`. Для начала можно скопировать [пример с очередью](examples/queue-depth.yaml).
2. Добавьте ID в список `rules` выбранного профиля. Удобно начать с [отдельного профиля](examples/profile.yaml).
3. Выполните `./alertcov validate --profile profiles/kubernetes-full.yaml` для изменённого профиля. Следующий запуск `audit` прочитает файлы заново. Пересборка для новых сценариев на поддерживаемых операциях не нужна.

```yaml
id: queue-depth
name: Queue depth
severity: warning
detect:
  any_of:
    - metric: app_queue_depth
      functions: {any_of: [raw]}
      condition: {operator: ">", value: 100}
      behavior:
        phases:
          - {name: normal, after: 2m, expect: inactive}
          - {name: overload, after: 5m, expect: firing, within: true}
          - {name: drained, after: 5m, expect: inactive, keep_firing: true}
        series:
          - values: [100, 101, 0]
scope: {resource: pod}
checks: [alert_exists, alert_scope, alert_health]
```

Этот сценарий проверяет, есть ли у каждого Pod алерт с условием `app_queue_depth > 100`. Аудитор читает YAML как критерии проверки и сопоставляет их с деревом реального выражения из vmalert. Создание алертов в кластере в задачу аудитора не входит.

| Поле | Что задаёт |
| --- | --- |
| `detect.any_of` | Варианты одного сценария. Для каждой цели достаточно одного варианта с успешными Exists, Scope и Health. |
| `metric`, `labels` | Исходная метрика и значения меток при отказе. Идентификаторы `namespace`, `pod` и `container` берутся из проверяемой цели. |
| `healthy_labels` | Значения меток нормального состояния. Например, `phase: Running` защищает от ложного совпадения с запросом ко всем фазам Pod. |
| `reasons` | Список обязательных значений метки `reason`. Все варианты должны задавать одинаковый список. Нельзя одновременно задавать `labels.reason`. |
| `functions.any_of` | `binary` по умолчанию различает 0 и 1, допускает `max_over_time`. `raw` требует прямого числового сравнения. `age` проверяет `time() - metric` в секундах. Для функций одного диапазона, например `increase`, `rate` или `avg_over_time`, нужно окно. |
| `window` | Включительные границы `min` и `max`. Одинаковые границы задают точное окно. Для `raw`, `age` и `binary` поле опускается. |
| `condition` | Для числовых условий должны совпасть оператор и порог. Для `binary` подходят сравнения, которые принимают 1 и отвергают 0. |
| `dependencies` | Группы обязательных сигналов, их условия и ключи соединения. См. [зависимости между метриками](#зависимости-между-метриками). |
| `behavior.phases`, `behavior.series` | Этапы синтетического теста и последовательности значений входных метрик. |
| `scope.resource` | Единица проверки — `pod`, `container` или `init_container`. Для Pod можно добавить `include: failed` или `include: deleting`. |

Пример из [правила OOMKilled](rules/kubernetes.oomkilled.yaml) допускает два источника сигнала.

```yaml
detect:
  any_of:
    - metric: kube_pod_container_status_last_terminated_reason
      labels: {reason: OOMKilled}
      condition: {operator: ">", value: 0}
      dependencies:
        - on: [namespace, pod, container]
          any_of:
            - metric: kube_pod_container_status_last_terminated_timestamp
              function: age
              condition: {operator: "<", value: 900}
            - metric: kube_pod_container_status_restarts_total
              function: increase
              window: 15m
              condition: {operator: ">", value: 0}
            - metric: kube_pod_container_status_restarts_total
              function: increase
              window: 15m
              condition: {operator: ">=", value: 1}
    - metric: container_oom_events_total
      functions: {any_of: [increase, rate]}
      window: {min: 1m, max: 15m}
      condition: {detect_positive_delta: true}
```

`detect_positive_delta: true` допускает `increase(...) > 0`, `increase(...) >= 1` и `rate(...) > 0`. В диапазон попадает и `7m`. Сравнение накопленного счётчика с нулём даёт UNKNOWN, поскольку событие могло произойти давно.

Старые файлы с `semantic`, `semantic_alternatives` и `checks: [{type: alert_exists}, ...]` по-прежнему читаются. Старые `requires` и `behavior.kind` также поддерживаются. В одной ветке выбирайте один способ задания зависимостей и один формат поведения. Для новых правил используйте `dependencies` и явные `phases` с `series`.

### Быстрая проверка выражения встроенной командой `simulate`

```sh
./alertcov validate --rules examples --profile examples/profile.yaml
./alertcov simulate --rule examples/queue-depth.yaml --case examples/queue-depth-case.yaml
./alertcov simulate --rule rules/kubernetes.oomkilled.yaml --case examples/oom-case.yaml
```

`simulate` проверяет совпадение выражения с правилом и вычисляет его на двух наборах синтетических данных. Успех требует `healthy_fires=false` и `failure_fires=true`. При ошибке, неподдерживаемом выражении или несовпадении команда возвращает код 1. Для проверки своего выражения добавьте `--expr 'app_queue_depth > 100'`.

В [примере OOM](examples/oom-case.yaml) серии соединяются по `instance`. Если изменить `owner` только в фильтре, выражение пропустит сбой. Наборы `healthy` и `failure` задают регулярные отсчёты с шагом `step`. Внутри каждого набора серии должны быть одинаковой длины. Для окна `7m` при шаге `1m` нужны восемь значений с исходной точкой. Для `time()` задайте поле `at` в Unix-секундах.

Симуляция оценивает последнюю точку. Поддерживаются селекторы, сравнения со скаляром, `increase`, `rate`, `min_over_time`, `max_over_time`, `avg_over_time`, `sum_over_time`, `sum`, `max` и `and on(...)`. Рост счётчика учитывает сбросы без экстраполяции. Длительность `for`, цепочки recording rules, реальные Scope и Health в симуляции не проверяются. Сам `audit` сохраняет прежний расчёт покрытия.

### OOMKilled после рестарта

В первой ветке [правила OOMKilled](rules/kubernetes.oomkilled.yaml) давность события подтверждают метка времени или прирост счётчика рестартов за 15 минут. Обе части соединения должны сохранить `namespace`, `pod` и `container`. Например, подходит такое выражение.

```promql
sum by (namespace, pod, container) (
  increase(kube_pod_container_status_restarts_total[15m])
) > 0
and on (namespace, pod, container)
(max by (namespace, pod, container) (
  kube_pod_container_status_last_terminated_reason{reason="OOMKilled"}
) == 1)
```

Для `kube_pod_container_status_restarts_total` задано `values: [2, 3, hold, hold, 4]`. Первый прирост совпадает с `OOMKilled`. При втором приросте на этапе `ordinary_restart` причина меняется на `Error`. Если алерт срабатывает и в этом случае, проверка завершается с `FAIL`.

### Примеры распознаваемых выражений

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

### Связь меток метрики и Kubernetes

В поставляемых профилях сопоставление `node_labels.owner` с меткой `owner` самого Pod задано явно.

```yaml
label_mappings:
  - metric: node_labels
    label: owner
    source: pod
    key: owner
```

Для метки ноды укажите `source: node`. Поле `key` содержит имя метки Kubernetes, например `example.org/team-name`. Каждая пара `metric` и `label` может встречаться в профиле один раз. В собственный профиль добавьте необходимые сопоставления явно. Они используются для сверки с данными Kubernetes и сохраняют реальные ключи соединения PromQL.

## Семантика статических проверок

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

Флаг `--details` показывает условия по каждому Pod и контейнеру. В стандартных профилях значение `owner` для сверки берётся из `metadata.labels.owner` конкретного Pod. Если kube-state-metrics экспортирует эту метку как `label_owner`, фильтр по владельцу Pod можно записать так.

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
- Аудит использует снимок Kubernetes. Удалённые ранее Pod и ephemeral containers вне области. Длительность `for` учитывается при поведенческом тестировании.
- Для `and` анализатор обнаруживает доказуемую несовместимость labels двух агрегированных векторов. Например, `sum by(namespace)(...{namespace=~"ns1|ns2"}) > 0 and count(...) > 0` даёт FAIL при стандартном сопоставлении. При `on()` или `ignoring(namespace)` такая несовместимость не доказана. Совпадение через `kube_pod_labels` с ключом pod поддерживается отдельно.
- В статическом режиме остальные join, неоднозначные или неподдерживаемые recording rules, сложные агрегации, bool-сравнения, offset и сложные rollup дают UNKNOWN для обнаруженных кандидатов.
- При ошибке Kubernetes или неполном ответе vmalert CLI возвращает код 1. Ошибка дополнительного запроса VM даёт UNKNOWN для затронутых целей.
- `--namespace` ограничивает выборку Kubernetes. Перед запросами в VictoriaMetrics статический анализатор исключает из отчёта алерты, чьи селекторы явно исключают все цели Deployment. Учитываются `=`, `!=`, `=~` и `!~` для namespace, pod, container и других известных labels. Для фильтрации по кластеру задайте `--cluster` и `--cluster-label`. Общие правила, частичные совпадения и кандидаты с неизвестными labels остаются для проверки Scope. Если все кандидаты исключены, сценарий получает FAIL с причиной `all matching alerts exclude this workload`.
- `--workers` задаёт число параллельных проверок Deployment (по умолчанию 4, допустимо 1–64). CLI группирует Pod одного Deployment и отправляет каждый запрос VictoriaMetrics заново с `nocache=1`. `--stats` выводит длительность, число запросов VM и ошибки в stderr.
- Успешный аудит возвращает код 0 независимо от процента покрытия. Отчёт содержит статусы для дальнейшей обработки.
- Поведенческая проверка использует искусственные отказы только внутри локальной VictoriaMetrics. В рабочей инфраструктуре отказы не создаются.

## Структура

- `internal/domain` — независимые доменные модели и расчёт покрытия.
- `internal/catalog` — загрузка и проверка YAML.
- `internal/provider` — Kubernetes, vmalert и VictoriaMetrics.
- `internal/engine` — сопоставление, анализ AST, статус здоровья, агрегация.
- `internal/behavior` — зависимости, синтетические данные и запуск `vmalert-tool unittest`.
- `internal/simulate` — локальная проверка выражений на синтетических данных.
- `cmd/alertcov` — CLI и отчёты.
