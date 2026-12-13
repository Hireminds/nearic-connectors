# Контракт двустороннего канала `nearic-bridge`, единого ядра CLI во всех плагинах и управления `voiceSettings`

**Фича**: [spec.md](../spec.md) · **Модель данных**: [data-model.md](../data-model.md) · **Шлюз сервиса**: `nearic-service` (`specs/005-voice-channel/contracts/voice-gateway.md`)

## 1. Единое локальное Go-ядро `nearic` и дуплексный протокол (`wss://<service-host>/connector/v1/voice/bridge`)

- **Единая поставка через `nearic` CLI**:
  - Все плагины маркетплейсов (`plugins/codex` → `bin/nearic mcp`, `plugins/claude` → `scripts/nearic mcp` + `PreToolUse` `session_id`, `plugins/openclaw` → проверка владельца + `bin/nearic`) и переносимый `skills/nearic/SKILL.md` вызывают один и тот же локальный Go-бинарь `nearic` и разделяют единую базу `SQLite` (`routes.sqlite3`) и единый подписанный Ed25519 профиль установки (`0600`) на хосте исполнения (`Mac`, `Linux`, удалённый `vps`).
  - Поскольку плагины используют локальный `stdio` запуск `nearic`, площадки автоматически ограничивают их локальными и `vps`-окружениями и не показывают в чисто облачных веб-чатах.
  - При `authorization_pending` на интерактивном локальном десктопе (без `SSH_CONNECTION` и `CI`) `nearic` автоматически открывает `verificationUri` в системном браузере параллельно с возвратом ссылки в чат.
- **Авторизация и жизненный цикл `nearic-bridge`**:
  1. Фоновый процесс `nearic-bridge` поднимается самим Go-ядром автоматически при появлении хотя бы одной подключённой сессии на хосте (`0 → ≥1`) и штатно завершается при `0` оставшихся сессий или `logout` (пользователь никогда не запускает мост вручную).
  2. `bridge.hello` (`Connector -> Service`) — подписывается ключом Ed25519 установки из `SQLite`, объявляет список привязанных на этом хосте разговоров (`sessionId`, `sourceKey`, `contextKey`) по точным нативным ID из `SQLite` и фактические возможности (`voiceWakeCapable`, `steer_mid_turn`, `queue_turn`, `interrupt_turn`, `live_deltas`, `inter_tick_progress`).
  3. `bridge.turn.prewarm` (`Service -> Connector`) — проверка доступности локального рантайма разговора в момент пробуждения колонки.
  4. `bridge.turn.deliver` (`Service -> Connector`) -> `bridge.turn.ack` (`Connector -> Service`) — доставка голосовой реплики владельца с фиксацией `targetSessionId` и возвратом `deliveryStatus`.
  5. `bridge.agent.event` (`Connector -> Service`) — мгновенная отправка `inter_tick_progress`, `assistant_delta`, `turn_completed` и `turn_failed` с монотонным `seq` для **всех** ходов текущей активной сессии колонки (как голосовых, так и начатых владельцем с клавиатуры в чате, с дедупликацией по ID хода).
  6. При коде закрытия `4401` / `4403` (`auth_revoked`) мост немедленно прекращает реконнекты и переводит статус в `auth_revoked`.

При `bridge.sessions.sync` изменение `voiceWakeCapable`, платформы, идентификатора разговора или ключей маршрута существующей сессии вызывает повторный `bridge.hello`. Локальный адрес разговора остаётся на машине.

В приватном профиле `voice-bridge.stamp` содержит версию, путь, размер и время изменения исполняемого файла на момент запуска. При автоматической замене приоритет имеет более высокая версия `MAJOR.MINOR.PATCH`. При равных номерах стабильный выпуск имеет приоритет перед предварительной сборкой. Для разных preview-сборок одного номера, установленных по разным путям, время изменения файла кандидата должно быть строго больше записанного при запуске моста. При одинаковом времени запущенный мост остаётся на месте. Если файл заменили по тому же пути, смена версии preview позволяет обновить мост. Если файл работающего моста удалён, допустима замена другой предварительной сборкой того же номера. Старую запись без версии обновляют при первом запуске совместимого клиента.

### Диагностика доставки

В отрицательном `bridge.turn.ack` необязательное поле `reason` принимает только коды `binding_missing`, `wake_disabled`, `cli_no_waiter`, `invalid_turn`, `invalid_conversation_id`, `adapter_missing`, `codex_binary_missing`, `codex_spawn_failed`, `codex_dial_failed`, `codex_initialize_failed`, `codex_thread_resume_failed`, `codex_turn_start_failed`, `codex_steer_failed`, `rpc_timeout` или `transport_closed`. При успехе и неизвестной причине поле отсутствует.

Служба сохраняет `PATH`, `NEARIC_CODEX_BIN` и `NEARIC_CODEX_APP_SERVER_URL` при установке. Адрес сервера имеет приоритет перед запуском процесса. Явно заданный бинарь обязателен. Без него мост проверяет `PATH`, затем Codex.app и стандартные каталоги установки CLI.

Адаптер Codex выбирает сервер в таком порядке:

1. `NEARIC_CODEX_APP_SERVER_URL`. `ws+unix://` и `ws://` работают по WebSocket. `unix://` работает по WebSocket, как `codex app-server --listen unix://PATH`, и переходит на построчный JSON, только если сторона не ответила на HTTP Upgrade. `tcp://` работает по построчному JSON.
2. Живой общий сокет `$CODEX_HOME/app-server-control/app-server-control.sock` (без `CODEX_HOME` — `~/.codex/...`) по WebSocket. Его используют Codex CLI, TUI и SSH-воркспейсы, поэтому голос и клавиатура попадают к одному владельцу треда. После разрыва адаптер ищет сокет заново.
3. Собственный `codex app-server --stdio`. Он держит блокировку записи треда, пока жив, поэтому адаптер закрывает его, когда нет активных ходов и очереди: через 4 с после хода и через 20 с после `bridge.turn.prewarm`.

Ходы, начатые другим клиентом того же сервера, отслеживаются по `turn/started`, `item/started`, `item/completed` и `turn/completed`. К ним применяется `midWorkPolicy`, а озвучка остаётся у наблюдателя транскрипта до перехвата голосом через `steer`.

**FIXME(codex-desktop-active-writer)**. Если `thread/resume` отвечает `-32600` с текстом `already has an active writer` (тред открыт другим процессом, например локальным Codex Desktop), адаптер добавляет реплику через экспериментальный `thread/queue/add` и отвечает `started_idle`. Владелец забирает её за 0–10 с. Наблюдатель транскрипта направляет этот ход в события исходного голосового хода, а не в клавиатурные. Это временный обход до перехода Codex Desktop на общий сокет.

В закрытом каталоге профиля рядом с `routes.sqlite3` мост хранит `voice-bridge.jsonl` и одну копию `.1` (до 1 МиБ каждая, права `0600`). Записи содержат только время UTC, тип события, сокращённые идентификаторы сессии и хода, адаптер, статус, код причины, счётчики, длительность, источник, вид события и длину текста. Положительный `bridge.turn_ack` хода, отправленного в очередь Codex, записывается с кодом `codex_thread_locked_queued`. В сам ACK этот код не попадает. При сбое запроса статуса маршрута запись `bridge.route_status_error` содержит только время, тип события, платформу, категорию ошибки и доступный HTTP-статус. Ошибка записи не прерывает доставку.

## 2. Привязка к рантаймам четырёх поддерживаемых поверхностей

| Поверхность | Точка входа плагина / скилла (всё → `nearic` CLI) | Входящая доставка с BOX (`idle` / `steer` / `queue` / `interrupt`) | Исходящий поток на BOX (и голосовые, и клавиатурные ходы активной сессии) |
|---|---|---|---|
| **Codex (Desktop и CLI, Mac/Linux/VPS)** | `.mcp.json` (`stdio`: `bin/nearic mcp`, нативный `_meta.threadId` сохраняется в `SQLite`). | Локальный JSON-RPC `Codex App Server` по `threadId` (`turn/start`, mid-turn `steer`, `queue`, `turn/interrupt`). | Прямой поток `Codex App Server` для голосовых ходов + живой наблюдатель транскрипта активного `threadId` для клавиатурных ходов (`commentary` → `inter_tick_progress`, ответ → `assistant_delta` / `turn_completed`, дедупликация активных голосовых ходов). |
| **Claude Code (Mac/Linux/VPS)** | `.mcp.json` (`stdio`: `scripts/nearic mcp`) + `PreToolUse` (`session_id` сохраняется в `SQLite`). | Двусторонний поток `claude --input-format stream-json --output-format stream-json --resume <session_id>`. | Прямой `stream_event` для голосовых ходов + живой наблюдатель транскрипта активного `session_id` для клавиатурных ходов (текст перед `tool_use` → `inter_tick_progress`, финальный ответ → `assistant_delta` / `turn_completed`, дедупликация). |
| **OpenClaw Gateway (Mac/Linux/VPS)** | Плагин `index.mjs` проверяет владельца (`currentOwner`) и вызывает `bin/nearic` (`SQLite`). | Подача реплики в верифицированный `sessionId` владельца (`steer` / `queue` / `abort`). | Подписка на события активного `sessionId` в Gateway (`assistant`, `tool`, `lifecycle`) для всех ходов активной сессии. |
| **Любой локальный агент со `SKILL.md` / CLI** | Вызов `nearic connect` (с `NEARIC_CONTEXT_ID` или `NEARIC_SHELL_ID` в `SQLite`). | Локальный защищённый loopback IPC демона (`nearic voice wait --json`). | Отправка ответа в тот же локальный IPC (`nearic voice reply`, `nearic voice progress`). |

---

## 3. Команды CLI и действие `voiceSettings`

### 3.1. CLI `nearic`

- `nearic connect / status / sessions / ping / continue / cancel / disconnect / logout` — единые операции сессий (автоматически управляют фоновым `nearic-bridge`).
- `nearic voice [--progress off|auto|all] [--policy steer|queue|interrupt] [--wake-word nearic|claw|claude|codex|tamagent]` — чтение и обновление голосовых настроек текущей привязанной сессии и колонки.
- `nearic voice wait [--session ID] [--timeout SEC] [--json]` ждёт одну реплику текущей или явно указанной сессии. По умолчанию и при `--timeout 0` ожидание длится до реплики, отмены или остановки моста. Положительное число секунд задаёт срок ожидания. При остановке моста слушатели получают `bridge_stopped`. При наличии слушателя мост подтверждает `started_idle`. Пока агент обрабатывает полученный ход, следующая реплика может ждать в очереди (`queued`). Иначе мост возвращает `runtime_offline` с причиной `cli_no_waiter`.
- `nearic voice reply [--turn ID] [--session ID] [--stdin | TEXT...] [--json]` завершает ход. Команда `nearic voice progress` с теми же параметрами передаёт промежуточный статус. Явный `--turn` адресует только этот активный ход. Без него CLI использует последний полученный незавершённый голосовой ход указанной или текущей сессии. Реплика в очереди становится активной только после получения через `wait`. Если активного хода нет, для привязанной сессии CLI отправляет событие с `origin: "keyboard"` и отдельным UUID хода. Неизвестный адрес не даёт права выбрать другой разговор.

### 3.2. Действие `nearic_voice_settings` в `nearic mcp`

- В локальном `stdio` сервере `nearic mcp` доступно управляющее действие `nearic_voice_settings` (`voiceProgress`, `midWorkPolicy`, `wakeWordId`).
- **Инвариант чистого чата (`FR-005`, `FR-009`, `FR-011`)**: никаких инструментов вида `nearic_speak` нет — пока разговор активен на колонке, любой обычный ответ агента (на голос или на сообщение с клавиатуры) автоматически поступает на колонку без вызова тулов и без тегов `[voice]`.
