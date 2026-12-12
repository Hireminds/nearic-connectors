# Implementation Plan: Голосовой мост живых разговоров агента

**Branch**: `[codex/003-voice-bridge-spec]` | **Date**: 2026-12-11 | **Spec**: [spec.md](spec.md) | **Architecture**: [docs/architecture/voice-bridge.md](../../docs/architecture/voice-bridge.md) | **ADR**: [0002-voice-bridge.md](../../docs/decisions/0002-voice-bridge.md)

**Input**: Feature specification from `/specs/003-voice-bridge/spec.md`

## Summary

Расширить общее ядро `nearic-connectors`, единый CLI `nearic` и адаптеры для **Codex (Desktop и CLI)**, **Claude Code** и **OpenClaw Gateway** полнодуплексным потоковым голосовым мостом (`wss://<service-host>/connector/v1/voice/bridge`): фоновая доставка распознанных голосовых реплик напрямую в существующий привязанный разговор без касания клавиатуры, управление политикой вброса в работающего агента с режимом по умолчанию `steer` («подхват между тиками инструментов») наряду с `queue` и `interrupt`, передача контекста реально прозвучавших слов после `Barge-in`, съём живого потока текстовых дельт (`assistant_delta`) и межтиковых статусов (`inter_tick_progress`) с `0 мс` лишнего времени основной LLM без голосовых тулов на каждый ход и без служебных тегов в чате, управление настройками `voiceSettings` (`voice_progress`, политика вброса, слово активации) и синхронное обновление всех поставляемых `SKILL.md`.

## Technical Context

**Language/Version**: Go `1.22+` (общее ядро и CLI `nearic`) + JavaScript `ESM` (Node.js `22.x` для плагина `OpenClaw Gateway`)

**Primary Dependencies**: Стандартная библиотека Go (`net/http`, `crypto/ed25519`, TLS/WebSocket RFC 6455 транспорт в `internal/core/`), `golang.org/x/sys`, `openclaw/plugin-sdk` (в плагине `distribution/remote/openclaw/`)

**Storage**: Существующий защищённый локальный профиль пользователя (`0600`, ключи установки Ed25519 и локальная привязка сокетов/сессий) + серверное состояние `nearic.connector_session` и `nearic.session_voice_settings`

**Testing**: `go test ./...`, интеграционные сценарии Python `unittest` с фикстурами трёх рантаймов (`tests/fixtures/desktop-app-server.py`, `claude-runtime.py`, `openclaw-gateway.py`, `tests/cli/test_voice_bridge.py`) и тесты Spec Kit (`tests/process/`)

**Target Platform**: macOS и Linux (рабочие станции разработчика с `Codex Desktop/CLI` и `Claude Code`, а также сервер/хост персонального `OpenClaw Gateway`)

**Project Type**: Единый CLI/фоновый демон коннектора + адаптеры и плагины агентских сред (`cli` + `adapters`)

**Performance Goals**: Локальные накладные расходы моста на доставку реплики в рантайм агента и возврат первой дельты `< 50 мс` (`SC-002`); `0` дополнительных раундов рассуждения основной языковой модели на обычных ответах; подхват уточнения `steer` строго между текущим и следующим тиком инструментов (`SC-003`)

**Constraints**: Единое локальное Go-ядро `nearic` и единая `SQLite` во всех поставляемых плагинах маркетплейсов (`Codex`, `Claude Code`, `OpenClaw`) и `SKILL.md` с автооткрытием окна входа в браузере на десктопе и автоматическим жизненным циклом `nearic-bridge` (`0 → ≥1 → 0`, `FR-001`, `FR-008`, `FR-010`); трансляция всех ходов активной сессии (и голосовых, и клавиатурных, с дедупликацией по ID хода, `FR-011`); строгая доставка только в явно привязанный существующий разговор (`nearic.connector_session`) с сохранением исходного адресата для уже начатого хода при переносе колонки; `0` служебных тегов (`[voice]` и др.) в видимой истории чатов (`SC-004`); мгновенное прекращение переподключений при отзыве доступа (`auth_revoked`)

**Scale/Scope**: 1 общее Go-ядро голосового моста, 3 целевые клиентские поверхности первой итерации (`Codex Desktop/CLI`, `Claude Code`, `OpenClaw Gateway`), синхронное обновление всех переносимых и пакетных `SKILL.md`

## Constitution Check

*GATE: Must pass before Phase 0 research. Re-check after Phase 1 design.*

- **I. Одна реализация общего коннектора — PASS**: Протокол `WSS`-моста, подпись запросов, фиксация `targetSessionId`, буферизация `turn_completed` при реконнекте и контракт `voiceSettings` реализуются один раз в `internal/core/`, а адаптеры `internal/codex/`, `internal/claude/` и `distribution/remote/openclaw/` отвечают только за локальный IPC и capabilities конкретного клиента.
- **II. Адресация существующего разговора — PASS**: Входящие голосовые реплики доставляются исключительно в существующий привязанный разговор без создания параллельных тредов; при переносе сессии колонки во время выполнения хода все дельты и завершение начатого хода сохраняют исходный `targetSessionId`.
- **III. Доступ и наблюдаемый результат — PASS**: Доступ коннектора проверяется и мгновенно отзывается на границе с сервисом (`auth_revoked`); учётные данные `BOX` и ключи провайдеров STT/TTS никогда не попадают в коннектор; статусы `injected_steer`, `queued`, `runtime_offline` и `voiceWakeCapable = false` явно различимы.
- **IV. Согласованная итерация и Living Spec — PASS**: Скоуп согласован владельцем в [spec.md](spec.md), долговечные архитектурные решения оформлены в [ADR 0002](../../docs/decisions/0002-voice-bridge.md), процесс следует `speckit` + `project:nearic-quality`.
- **V. Проверяемость и публикация — PASS**: Программные проверки на фикстурах всех трёх клиентов отделены от живой сквозной приёмки с `BOX`; публичные материалы используют только синтетические идентификаторы.

*Повторная проверка после Phase 1 (`research.md`, `data-model.md`, `contracts/connector-voice-bridge.md`, `quickstart.md`)*: **PASS** — нарушений Конституции нет.

## Project Structure

### Documentation (this feature)

```text
specs/003-voice-bridge/
├── plan.md                              # Архитектурный план реализации коннектора
├── research.md                          # Решения Phase 0 (фоновый мост, steer на 3 клиентах, дельты без тулов)
├── data-model.md                        # Канонические сущности моста и поля с ограничениями
├── quickstart.md                        # Модульные и сквозные сценарии проверки на 3 клиентах
├── contracts/
│   └── connector-voice-bridge.md        # Протокол WSS-моста, привязки к 3 рантаймам, CLI и MCP voiceSettings
└── tasks.md                             # Пошаговый список задач ($speckit-tasks)

docs/decisions/
└── 0002-voice-bridge.md                 # Долгоживущий ADR голосового моста живых разговоров
```

### Source Code (repository root)

```text
cmd/
└── nearic/
    └── main.go                          # Подкоманды nearic voice-bridge и nearic voice

internal/
├── core/
│   ├── voice_bridge.go                  # Клиент WSS /connector/v1/voice/bridge, реконнект, TTL завершения и auth_revoked
│   ├── voice_bridge_test.go
│   ├── voice_settings.go                # Операции чтения/обновления VoiceSessionControl (voice_progress, policy, wakeWord)
│   └── voice_settings_test.go
├── codex/
│   ├── voice_adapter.go                 # Доставка idle/steer/queue/interrupt и съём дельт через Codex App Server RPC
│   └── voice_adapter_test.go
├── claude/
│   ├── voice_adapter.go                 # Потоковый адаптер Claude Code (stream-json: steer/queue/interrupt и дельты)
│   └── voice_adapter_test.go
└── guidance/
    └── voice_guidance.go                # Единые тексты правил голосового режима и честных capabilities поверхностей

distribution/
└── remote/
    ├── openclaw/
    │   └── index.mjs                    # Голосовой мост персонального OpenClaw Gateway (privateSession + agent.events)
    ├── claude/                          # Синхронизированные хуки/инструкции плагина Claude
    ├── codex/                           # Синхронизированный пакет плагина Codex
    └── skills/
        └── nearic/
            └── SKILL.md                 # Обновлённые инструкции естественного голосового ответа и ручки voice_progress

skills/
└── nearic/
    └── SKILL.md                         # Переносимый скилл, синхронный с distribution/remote/skills/nearic/SKILL.md

tests/
├── cli/
│   ├── test_cli.py                      # Существующие проверки CLI
│   └── test_voice_bridge.py             # Сквозные тесты steer/queue/interrupt, barge-in и дельт на 3 фикстурах клиентов
├── fixtures/
│   ├── desktop-app-server.py            # Расширение фикстуры Codex поддержкой mid-turn steer и потока дельт
│   ├── claude-runtime.py                # Расширение фикстуры Claude Code потоковым режимом stream-json
│   └── openclaw-gateway.py              # Расширение фикстуры OpenClaw событиями assistant/tool/lifecycle
└── process/                             # Тесты Spec Kit workflows и состояния задач
```

**Structure Decision**: Общая транспортная и доменная логика голосового моста размещается в `internal/core/`, тонкие адаптеры локальных протоколов — в `internal/codex/` и новом пакете `internal/claude/`, интеграция с персональным шлюзом OpenClaw — в `distribution/remote/openclaw/index.mjs`, а инструкции агентам синхронно обновляются в обоих `SKILL.md`.

## Complexity Tracking

Нарушений Конституции нет.
