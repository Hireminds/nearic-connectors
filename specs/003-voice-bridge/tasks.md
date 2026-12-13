# Tasks: Голосовой мост живых разговоров агента

**Input**: Design documents from `/specs/003-voice-bridge/`

**Prerequisites**: `plan.md`, `spec.md`, `research.md`, `data-model.md`, `contracts/connector-voice-bridge.md`, `quickstart.md`

**Tests**: Каждая задача включает модульные тесты Go (`internal/.../*_test.go`) и интеграционные проверки на фикстурах трёх целевых поверхностей Итерации 1 (`Codex`, `Claude Code`, `OpenClaw Gateway`) в `tests/cli/test_voice_bridge.py` согласно Конституции (`Принцип I`, `Принцип V`).

**Organization**: Задачи сгруппированы по фазам и пользовательским историям (`US1..US4`) и снабжены якорями `### T001..T014` для прямой привязки из Linear.

## Format: `[ID] [P?] [Story] Description`

- **[P]**: Можно выполнять параллельно (разные файлы, нет блокирующих зависимостей)
- **[Story]**: Принадлежность пользовательской истории (`[US1]`, `[US2]`, `[US3]`, `[US4]`)
- Каждая задача указывает точные пути файлов и канонические поля `data-model.md`

---

## Phase 1: Setup (Shared Infrastructure)

**Purpose**: Интерфейсы потоковых адаптеров рантаймов и поддержка `steer` / дельт в фикстурах трёх клиентов.

### T001

- [x] T001 **Подготовить общие интерфейсы потоковых адаптеров и расширить фикстуры `Codex`, `Claude Code` и `OpenClaw`.** Создать `internal/core/voice_runtime.go` и `internal/claude/doc.go`, а также добавить поддержку mid-turn `steer`, `queue`, `interrupt` и потоковых дельт в `tests/fixtures/desktop-app-server.py`, `tests/fixtures/claude-runtime.py` и `tests/fixtures/openclaw-gateway.py`.

---

## Phase 2: Foundational (Blocking Prerequisites)

**Purpose**: Единый полнодуплексный клиент `WSS` `/connector/v1/voice/bridge` в Go-ядре с контролем отзыва доступа и фиксацией адресата начатого хода.

### T002

- [x] T002 **Реализовать в общем ядре клиент `WSS` `/connector/v1/voice/bridge` с проверкой отзыва и сохранением адресата хода.** Создать `internal/core/voice_bridge.go` и модульные тесты `internal/core/voice_bridge_test.go` по `contracts/connector-voice-bridge.md` и согласно `data-model.md` для `ConnectorVoiceBridge.adapterKind`, `ConnectorVoiceBridge.connectionState`, `ConnectorVoiceBridge.sessionId`, `ConnectorVoiceBridge.sourceKey`, `ConnectorVoiceBridge.contextKey`, `ConnectorVoiceBridge.voiceWakeCapable`, `ConnectorVoiceBridge.pendingCompletionTtlMs`.

**Checkpoint**: Общий защищённый транспорт `ConnectorVoiceBridge` готов к подключению трёх клиентов.

---

## Phase 3: User Story 1 - Входящая голосовая реплика в уже открытый разговор Codex, Claude Code и OpenClaw (Priority: P1) 🎯 MVP

**Goal**: Автоматическая доставка распознанной голосовой реплики в существующий привязанный разговор `Codex (Desktop/CLI)`, `Claude Code` и `OpenClaw Gateway` без касания клавиатуры, без создания чатов-двойников и без утечки в соседние открытые треды.

**Independent Test**: При двух открытых разговорах `A` и `B` на каждой из трёх площадок убедиться, что `100%` голосовых реплик попадают строго в историю привязанного разговора `A`.

### T003

- [x] T003 [US1] **Реализовать адресную доставку входящих голосовых реплик в существующий разговор `Codex`, `Claude Code` и `OpenClaw Gateway`.** Создать `internal/codex/voice_adapter.go`, `internal/codex/voice_adapter_test.go`, `internal/claude/voice_adapter.go`, `internal/claude/voice_adapter_test.go`, расширить плагин `distribution/remote/openclaw/index.mjs` (с проверкой `privateSession` и `lifecycleRevision` владельца), добавить команду `nearic voice-bridge` в `cmd/nearic/main.go` и интеграционные тесты в `tests/cli/test_voice_bridge.py` согласно `data-model.md` для `InboundVoiceTurn.turnId`, `InboundVoiceTurn.targetSessionId`, `InboundVoiceTurn.transcript`, `InboundVoiceTurn.deliveryStatus`.

### T008

- [x] T008 [US1] **Перевести все плагины маркетплейсов на единое локальное Go-ядро `nearic` (`SQLite`), добавить автооткрытие окна входа на десктопе и выровнять иконку каталога.** Обновить упаковку плагинов в `scripts/package-runtime.py` и `distribution/runtime/` (`plugins/codex` -> `bin/nearic mcp`, `plugins/claude` -> `scripts/nearic mcp` с инжекцией `session_id` из `PreToolUse` без корневой папки `bin/`, `plugins/openclaw` -> `bin/nearic` с проверкой владельца), поддержать контекст `Claude Code` и автооткрытие `verificationUri` в системном браузере на локальном десктопе в `internal/codex/runtime.go` и `internal/core/`, отцентрировать `distribution/remote/codex/assets/nearic-icon.svg` и обновить проверки упаковки в `tests/`.

### T010

- [x] T010 [US1] [US4] **Исправить голосовой канал самостоятельного CLI (`FR-013`): `VoiceWakeCapable` для `terminal`/`portable`, бессрочный `nearic voice wait` (`cli_no_waiter`), `nearic voice reply`/`progress` без `--turn` и правила `SKILL.md`.** Обновить `internal/core/voice_settings.go`, `internal/core/voice_cli_adapter.go`, `internal/core/voice_cli.go`, `cmd/nearic-runtime/main.go`, `cmd/nearic/main.go`, `skills/nearic/SKILL.md`, `distribution/CLI.md` и `distribution/SKILLS.md` согласно `data-model.md` для `ConnectorVoiceBridge.voiceWakeCapable`, `InboundVoiceTurn.deliveryStatus` и `OutboundDeltaEvent.kind`.

### T011

- [x] T011 [US1] **Реализовать универсальный потоковый приём `nearic voice listen` (NDJSON) и прозрачную PTY-обёртку `nearic wrap` (`FR-013`).** Создать `internal/core/voice_listen.go`, `internal/core/voice_wrap.go`, `internal/core/voice_wrap_linux.go`, `internal/core/voice_wrap_darwin.go` и подключить общую FIFO-очередь подписчиков в `internal/core/voice_cli_adapter.go`, `cmd/nearic-runtime/` и `cmd/nearic/` согласно `data-model.md` для `InboundVoiceTurn.turnId`, `InboundVoiceTurn.targetSessionId`, `InboundVoiceTurn.transcript`.

### T012

- [x] T012 [US1] [US2] **Перевести адаптер `Codex` на `WebSocket-over-Unix` к `app-server-control.sock`, добавить учёт внешних ходов, освобождение блокировки `--stdio` и временный `thread/queue/add` fallback (`FR-015`).** Создать `internal/codex/appserver_ws.go` и `internal/codex/voice_lock_queue.go`, расширить `internal/codex/voice_adapter.go`, `internal/codex/voice_observer.go` и `distribution/CODEX.md` согласно `data-model.md` для `InboundVoiceTurn.deliveryStatus`, `InboundVoiceTurn.midWorkPolicy` и `OutboundDeltaEvent.turnId`.

### T013

- [x] T013 [US1] [US3] **Перевести голосовой вход открытой сессии `Claude Code` на штатный MCP-канал `notifications/claude/channel` с подтверждением доставки и резервным `--resume` (`FR-016`).** Создать `internal/claude/channel*.go`, `internal/claude/voice_channel.go`, `internal/claude/claude_exe.go`, расширить `internal/codex/mcp.go`, `internal/codex/runtime.go`, `internal/claude/voice_adapter.go`, `internal/claude/voice_observer.go` и `distribution/CLAUDE.md` согласно `data-model.md` для `InboundVoiceTurn.deliveryStatus` и `OutboundDeltaEvent.turnId`.

### T014

- [x] T014 [US1] **Защитить `voice-bridge.stamp` от автоматического даунгрейда и пересинхронизировать `bridge.hello` при смене параметров привязки (`FR-014`).** Обновить `internal/core/voice_daemon.go`, `internal/core/voice_bridge.go`, `internal/core/voice_bridge_log.go`, `internal/core/session_management.go` и `internal/core/voice_settings.go` согласно `data-model.md` для `ConnectorVoiceBridge.voiceWakeCapable` и `ConnectorVoiceBridge.sessionId`.

### T015

- [x] T015 [US1] [US2] **Предотвратить автовыход `nearic voice-bridge` при транзитном сбое проверки статуса маршрута (`FR-014`) и ограничить ожидание границы инструмента в `PolicySteer` (`FR-003`).** Добавить учёт неразрешённых локальных маршрутов и фоновый повтор в `internal/core/voice_settings.go`, `internal/core/voice_bridge.go`, `cmd/nearic-runtime/main.go` и `cmd/nearic/main.go`, очистку фоновых PTY-инструментов при новом `agentMessage` и досекундное окно ожидания шага инструмента (`800 мс`) в `internal/codex/voice_adapter.go` и `internal/claude/voice_adapter.go` с регрессионными проверками в `internal/core/voice_bridge_test.go`, `internal/codex/voice_tiers_test.go` и `internal/claude/voice_adapter_test.go`.

**Checkpoint**: Входящие устные реплики с колонки сразу запускают ход в существующем разговоре всех трёх клиентов.

---

## Phase 4: User Story 2 - Вброс реплики в занятого агента («подхват между тиками» `steer`) и контекст перебивания (Priority: P1)

**Goal**: Настраиваемая политика подачи реплики в работающего агента с режимом по умолчанию `steer` (вклейка между завершением текущего вызова инструмента и следующим шагом рассуждения), `queue` и `interrupt`, а также передача агенту контекста реально услышанных слов после `Barge-in`.

**Independent Test**: На задаче из `3+` вызовов инструментов подать голосовое уточнение во время шага `1` и подтвердить подхват уже на шаге `2` в режиме `steer`, работу `queue`/`interrupt` и передачу `interruptedSpokenPrefix`.

### T004

- [x] T004 [US2] **Реализовать межтиковый подхват `steer` по умолчанию (`queue`, `interrupt`) и передачу контекста слова перебивания (`Barge-in`) на трёх клиентах.** Расширить диспетчер в `internal/core/voice_bridge.go` и адаптеры `internal/codex/voice_adapter.go`, `internal/claude/voice_adapter.go`, `distribution/remote/openclaw/index.mjs` с проверкой многошаговых задач в `tests/cli/test_voice_bridge.py` согласно `data-model.md` для `InboundVoiceTurn.midWorkPolicy`, `InboundVoiceTurn.interruptedSpokenPrefix`, `InboundVoiceTurn.interruptedPlayedMs`.

**Checkpoint**: Владелец может голосом направлять занятого агента между тиками тулов и перебивать ответы без потери смысла.

---

## Phase 5: User Story 3 - Нативный поток дельт текста и межтиковых статусов без голосовых тулов и тегов в чате (Priority: P1)

**Goal**: Прямой потоковый съём текстовых дельт (`assistant_delta`), межтиковых комментариев перед инструментами (`inter_tick_progress`) и маркера `turn_completed` с локальной задержкой `< 50 мс`, `0` лишних раундов LLM и `100%` чистым текстом в истории чата.

**Independent Test**: Проверить на всех трёх клиентах ход с вызовами инструментов и ответом: задержка моста `< 50 мс`, `0` вызовов голосовых тулов, отсутствие тегов `[voice]` в чате и приход `inter_tick_progress` + `assistant_delta` + `turn_completed`.

### T005

- [x] T005 [US3] **Реализовать нативный потоковый съём текстовых дельт и межтиковых статусов (`inter_tick_progress`) без голосовых тулов и без тегов в чате.** Расширить `internal/core/voice_bridge.go`, `internal/codex/voice_adapter.go`, `internal/claude/voice_adapter.go` и подписку `agent.events` в `distribution/remote/openclaw/index.mjs`, добавить замеры задержки `< 50 мс` и чистоты истории чата в `tests/cli/test_voice_bridge.py` согласно `data-model.md` для `OutboundDeltaEvent.sessionId`, `OutboundDeltaEvent.turnId`, `OutboundDeltaEvent.kind`, `OutboundDeltaEvent.seq`, `OutboundDeltaEvent.text`.

### T009

- [x] T009 [US3] **Транслировать на колонку клавиатурные ходы активной сессии в `Codex`, `Claude Code` и `OpenClaw` с дедупликацией по ID хода.** Добавить живой наблюдатель транскриптов и событий активных привязанных разговоров в `internal/codex/voice_adapter.go`, `internal/claude/voice_adapter.go`, `internal/core/voice_bridge.go` и `distribution/remote/openclaw/index.mjs` для автоматической отправки `inter_tick_progress`, `assistant_delta` и `turn_completed` всех клавиатурных ходов активной сессии без повторной отправки голосовых ходов и с покрытием в `go test ./...` и `tests/cli/test_voice_bridge.py`.

**Checkpoint**: Стриминг ответов и статусов работает с первых слов с нулевыми накладными расходами основной LLM.

---

## Phase 6: User Story 4 - Управление ручкой `voice_progress`, политиками голоса и обновление скиллов (Priority: P2)

**Goal**: Управление `voice_progress` (`off / auto / all`), политикой вброса и словом активации через `nearic voice` и MCP `voiceSettings`, честная публикация `voiceWakeCapable = false` на чисто облачных поверхностях и синхронное обновление всех `SKILL.md`.

**Independent Test**: Переключить `voice_progress` и слово активации из CLI и MCP, проверить `voiceWakeCapable = false` без фонового демона и сверить тексты всех `SKILL.md`.

### T006

- [x] T006 [P] [US4] **Добавить команду `nearic voice`, поддержку MCP `voiceSettings`, честные capabilities поверхностей и обновить все `SKILL.md`.** Создать `internal/core/voice_settings.go`, `internal/core/voice_settings_test.go` и `internal/guidance/voice_guidance.go`, обновить `internal/core/runtime_action.go`, `cmd/nearic/main.go`, `skills/nearic/SKILL.md`, `distribution/remote/skills/nearic/SKILL.md` и проверки пакетов в `tests/cli/test_cli.py` согласно `data-model.md` для `VoiceSessionControl.requestId`, `VoiceSessionControl.voiceProgress`, `VoiceSessionControl.midWorkPolicy`, `VoiceSessionControl.wakeWordId`.

**Checkpoint**: Ручка `voice_progress`, политики и скиллы синхронно работают во всех пакетах и CLI.

---

## Phase 7: Polish & Cross-Cutting Concerns

**Purpose**: Обновление документации и сквозная приёмка на живых клиентах и `BOX-3B`.

### T007

- [ ] T007 **Обновить руководство коннекторов и пройти сквозную приёмку голосового моста на реальных клиентах `Codex`, `Claude Code`, `OpenClaw` и `BOX`.** Обновить описание команд в `README.md`, выполнить `go test ./...`, интеграционные тесты `tests/cli/` и сквозную живую проверку `SC-001..SC-004` по `specs/003-voice-bridge/quickstart.md` с фиксацией проверенных версий клиентов и ограничений.

---

## Dependencies & Execution Order

- **T001 (Setup)** -> **T002 (Foundational)** блокируют `T003..T006`.
- **T003 (`[US1]`)** и **T006 (`[P] [US4]`)** могут выполняться параллельно сразу после `T002`.
- **T004 (`[US2]`)** и **T005 (`[US3]`)** расширяют адаптеры `T003`.
- **T007 (Polish & Live Acceptance)** завершает сквозную приёмку трёх репозиториев.

## Parallel Example

```bash
Task: "T003 [US1] Реализовать адресную доставку входящих голосовых реплик в Codex, Claude Code и OpenClaw Gateway"
Task: "T006 [P] [US4] Добавить команду nearic voice, поддержку MCP voiceSettings и обновить все SKILL.md"
```

## Implementation Strategy

1. **MVP (`T001..T003` + `T005`)**: Общий мост `WSS`, адресная доставка реплик в существующий разговор трёх клиентов и обратный поток дельт без голосовых тулов.
2. **Живое управление в работе (`T004` + `T006`)**: Межтиковый `steer`, контекст слова `Barge-in`, ручка `voice_progress` и обновлённые скиллы.
3. **Сквозная приёмка (`T007`)**: Верификация на реальных версиях `Codex`, `Claude Code`, `OpenClaw` и физическом `BOX-3B`.
