# Архитектура единого ядра `Nearic CLI` и двустороннего канала `nearic-bridge` (`Nearic Connectors`)

Статус: Принято к реализации (обновлено 2026-12-12). Связанные документы: [доменная спецификация](../../specs/003-voice-bridge/spec.md) · [план реализации](../../specs/003-voice-bridge/plan.md) · [контракт моста](../../specs/003-voice-bridge/contracts/connector-voice-bridge.md) · [ADR 0002](../decisions/0002-voice-bridge.md).

## 1. Общая сквозная схема: все плагины как тонкие обёртки вокруг единого Go-бинаря `nearic`

```mermaid
flowchart LR
  subgraph PLUGINS["1. Тонкие обёртки площадок (0 своей логики, локально и на VPS)"]
    P_CDX["Плагин Codex (Desktop и CLI) -> stdio: bin/nearic mcp"]
    P_CLD["Плагин Claude Code -> stdio: scripts/nearic mcp (+ PreToolUse ID)"]
    P_OCW["Плагин OpenClaw Gateway -> проверка владельца -> bin/nearic"]
    P_SKL["Переносимый SKILL.md и Терминал -> nearic CLI"]
  end

  subgraph HOST["2. Единое ядро на хосте исполнения (один Go-бинарь nearic)"]
    ENTRY["Точка входа бинаря: операции сессий + автооткрытие окна входа в браузере"]
    SQLITE["БД SQLite (routes.sqlite3): единый вход Ed25519 + точные нативные ID чатов"]
    BRIDGE["Фоновый демон nearic-bridge (автостарт при >0 сессий, выход при 0)"]

    ENTRY <--> SQLITE
    ENTRY -->|"Под капотом"| BRIDGE
    BRIDGE <--> SQLITE
  end

  subgraph SVC["3. Nearic Service (nearic.ru)"]
    API["HTTPS API установок + WSS /connector/v1/voice/bridge"]
    HUB["VoiceHub + SpeechOutputGateway (Soniox STT, gpt-5.4-nano, ElevenLabs Полярник)"]
    PG["БД PostgreSQL (аккаунты, BOX, активные сессии, настройки)"]
    API <--> HUB
    HUB <--> PG
  end

  subgraph BOX["4. Колонка Nearic BOX-3B"]
    AUDIO["ESP-AFE дуплекс + буферы в PSRAM + опциональный споттер TFLM"]
  end

  P_CDX --> ENTRY
  P_CLD --> ENTRY
  P_OCW --> ENTRY
  P_SKL --> ENTRY

  ENTRY -->|"Подписанный HTTPS"| API
  BRIDGE <-->|"Один постоянный двусторонний WSS"| API
  HUB <-->|"HTTPS sync + WSS 20 мс"| AUDIO
```

---

## 2. Вброс реплики в работающего агента (`steer` по умолчанию) и контекст перебивания

```mermaid
flowchart TD
  IN["Пришёл bridge.turn.deliver (targetSessionId фиксируется за ходом)"] --> BGI["Проверка Barge-in предыдущего ответа"]
  BGI --> CTX["При необходимости добавить interruptedSpokenPrefix и playedMs"]
  CTX --> STATE["Состояние привязанного разговора на хосте"]

  STATE -->|"Свободен (idle)"| IDLE["Запустить новый ход в существующем разговоре (started_idle)"]
  STATE -->|"Выполняет шаг инструмента"| POL["Политика midWorkPolicy сессии"]

  POL -->|"steer (дефолт)"| STEER["Дождаться конца текущего тула -> подать перед следующим тиком мысли (injected_steer)"]
  POL -->|"queue"| QUEUE["Поставить следующим ходом после всей задачи + озвучить короткое подтверждение (queued)"]
  POL -->|"interrupt"| INT["Штатно остановить активный ход клиента и подать новую реплику (interrupted_and_started)"]
```

---

## 3. Единый поток на колонку для голосовых и клавиатурных ходов активной сессии

```mermaid
flowchart LR
  subgraph ACTIVE["Активный привязанный разговор колонки (Чат A)"]
    SRC_V["Ход начат голосом с микрофона BOX"]
    SRC_K["Ход начат с клавиатуры в окне чата"]
    TURN["Генерация агента: комментарий перед тулом -> инструмент -> финальный ответ"]
    SRC_V --> TURN
    SRC_K --> TURN
  end

  subgraph BRIDGE["nearic-bridge (дедупликация по ID хода)"]
    E1["inter_tick_progress (фильтруется ручкой voice_progress)"]
    E2["assistant_delta (стримится с первых 3-4 слов)"]
    E3["turn_completed + fullText (дословное завершение или выжимка gpt-5.4-nano)"]
  end

  TURN --> E1
  TURN --> E2
  TURN --> E3
```
