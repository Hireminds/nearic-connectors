# Архитектура голосового моста живых разговоров (`Nearic Connectors`)

Статус: Принято к реализации (Итерация 1). Связанные документы: [доменная спецификация](../../specs/003-voice-bridge/spec.md) · [план реализации](../../specs/003-voice-bridge/plan.md) · [контракт моста](../../specs/003-voice-bridge/contracts/connector-voice-bridge.md) · [ADR 0002](../decisions/0002-voice-bridge.md).

## 1. Общая сквозная схема и роль моста коннектора

```mermaid
flowchart LR
  subgraph BOX["1. Колонка Nearic BOX-3B"]
    WAKE["Локальный споттер + пребуфер 500 мс + дуплекс AEC"]
    SPK["Динамик ES8311 + позы 3D-персонажа"]
  end

  subgraph SVC["2. Nearic Service"]
    VH["VoiceHub (прогрев, STT RU+EN, таймер 700 мс, Barge-in)"]
    OGW["SpeechOutputGateway (voice_progress, 3-4 слова, дайджест 6 стр)"]
  end

  subgraph CONN["3. Nearic Connectors (общее ядро + 3 адаптера)"]
    CORE["Общий WSS-клиент /connector/v1/voice/bridge (Ed25519 / OAuth)"]
    CDX["Адаптер Codex (Desktop и CLI): Codex App Server JSON-RPC"]
    CLD["Адаптер Claude Code: двусторонний поток stream-json"]
    OCW["Плагин OpenClaw Gateway: privateSession + agent.events"]
    WEB["Чисто облачный веб-чат без демона: честный статус voiceWakeCapable = false"]

    CORE --> CDX
    CORE --> CLD
    CORE --> OCW
  end

  WAKE -->|"WSS 20 мс"| VH
  VH -->|"bridge.turn.deliver (дословно + префикс Barge-in)"| CORE
  CORE -->|"bridge.agent.event (progress / delta / completed)"| OGW
  OGW -->|"WSS 20 мс"| SPK
```

---

## 2. Вброс реплики в работающего агента (`steer` по умолчанию) и контекст перебивания

```mermaid
flowchart TD
  IN["Пришёл bridge.turn.deliver (targetSessionId фиксируется за ходом)"] --> BGI{"Был Barge-in предыдущего ответа?"}
  BGI -->|"Да"| CTX["Прикрепить контекст реально услышанных слов (interruptedSpokenPrefix, playedMs)"]
  BGI -->|"Нет"| STATE{"Состояние привязанного разговора"}
  CTX --> STATE

  STATE -->|"Свободен (idle)"| IDLE["Запустить новый ход в существующем разговоре (started_idle)"]
  STATE -->|"Выполняет шаг инструмента"| POL{"Политика midWorkPolicy"}

  POL -->|"steer (дефолт)"| STEER["Дождаться конца текущего тула -> подать перед следующим тиком мысли (injected_steer)"]
  POL -->|"queue"| QUEUE["Поставить следующим ходом после всей задачи + озвучить короткое подтверждение (queued)"]
  POL -->|"interrupt"| INT["Штатно остановить активный ход клиента и подать новую реплику (interrupted_and_started)"]
```

---

## 3. Нативный съём дельт без голосовых тулов и без тегов `[voice]` в чате

```mermaid
flowchart LR
  subgraph RUNTIME["Штатный ход агента (0 лишних раундов LLM, чистая история чата)"]
    T1["Короткий комментарий агента перед вызовом Read / Bash / Grep"]
    T2["Выполнение рабочего инструмента"]
    T3["Генерация финального ответа токенами"]
    T4["Завершение хода рантайма"]
    T1 --> T2 --> T3 --> T4
  end

  subgraph BRIDGE["OutboundDeltaEvent -> Nearic Service"]
    E1["kind: inter_tick_progress (фильтруется ручкой voice_progress)"]
    E2["kind: assistant_delta (стримится в TTS с первых 3-4 слов)"]
    E3["kind: turn_completed + fullText (финализация или выжимка документа)"]
  end

  T1 -->|"до 50 мс"| E1
  T3 -->|"по мере генерации"| E2
  T4 -->|"гарантированный маркер"| E3
```
