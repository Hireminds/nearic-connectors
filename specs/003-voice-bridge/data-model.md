# Модель данных и состояний: Голосовой мост живых разговоров агента

**Фича**: [spec.md](spec.md) · **План**: [plan.md](plan.md) · **Дата**: 2026-12-11

## 1. Канонические сущности коннектора

### `ConnectorVoiceBridge` (Голосовой мост коннектора)

Описывает активное полнодуплексное `WSS`-соединение фонового процесса `nearic` или плагина `OpenClaw Gateway` с `Nearic Service` и набор обслуживаемых локальных разговоров.

| Поле (`Entity.field`) | Тип | Ограничения и правила валидации |
|---|---|---|
| `ConnectorVoiceBridge.adapterKind` | `string` | Обязательный идентификатор адаптера; строго одно из: `auto`, `codex`, `claude_code`, `openclaw`, `remote_web_readonly`. |
| `ConnectorVoiceBridge.connectionState` | `string` | Текущее состояние канала к сервису: `disconnected`, `connecting`, `ready`, `auth_revoked`. При `auth_revoked` автоматические повторы подключения запрещены. |
| `ConnectorVoiceBridge.sessionId` | `string` | Обязательный UUIDv4 серверной сессии (`nearic.connector_session`, `36` символов `^[0-9a-f-]{36}$`). |
| `ConnectorVoiceBridge.sourceKey` | `string` | Обязательный непрозрачный ключ источника разговора `16..128` символов (`^[a-zA-Z0-9_-]{16,128}$`). |
| `ConnectorVoiceBridge.contextKey` | `string` | Обязательный непрозрачный ключ проверенного контекста разговора `16..128` символов (`^[a-zA-Z0-9_-]{16,128}$`). |
| `ConnectorVoiceBridge.voiceWakeCapable` | `bool` | `true` только при наличии живого локального рантайма (`codex`, `claude_code`), локального CLI-адаптера (`terminal`, `portable`) или персонального `OpenClaw Gateway`; `false` для чисто облачных веб-чатов без фонового приёмника. |
| `ConnectorVoiceBridge.pendingCompletionTtlMs` | `int` | Срок актуальности буферизованного маркера `turn_completed` при кратковременном реконнекте; диапазон `5000..60000` мс (по умолчанию `30000` мс). |

---

### `InboundVoiceTurn` (Входящее голосовое событие разговора)

Представляет распознанную реплику владельца, поступившую из `Nearic Service` для подачи в конкретный привязанный разговор.

| Поле (`Entity.field`) | Тип | Ограничения и правила валидации |
|---|---|---|
| `InboundVoiceTurn.turnId` | `string` | Обязательный UUIDv4 голосового хода (`36` символов). |
| `InboundVoiceTurn.targetSessionId` | `string` | Обязательный UUIDv4 целевой сессии на момент начала хода; фиксируется за ходом даже при последующем переносе привязки колонки на другой разговор. |
| `InboundVoiceTurn.transcript` | `string` | Обязательный непустой UTF-8 текст распознанной реплики владельца после `trim` (`1..8000` символов). |
| `InboundVoiceTurn.midWorkPolicy` | `string` | Политика подачи при занятом агенте; строго одно из: `steer` (по умолчанию), `queue`, `interrupt`. |
| `InboundVoiceTurn.interruptedSpokenPrefix` | `string` | Необязательный реально прозвучавший до `barge-in` префикс предыдущего ответа (`0..4000` символов; пустая строка, если перебивания не было). |
| `InboundVoiceTurn.interruptedPlayedMs` | `int` | Позиция остановки предыдущего ответа в миллисекундах (`0..3600000`; `0`, если перебивания не было). |
| `InboundVoiceTurn.deliveryStatus` | `string` | Наблюдаемый итог подачи в рантайм: `started_idle`, `injected_steer`, `queued`, `interrupted_and_started`, `runtime_offline`, `context_mismatch`. |

---

### `OutboundDeltaEvent` (Исходящее событие потока дельт хода)

Единица нативного потокового вывода агента, передаваемая в голосовой шлюз сервиса без вызовов голосовых инструментов и без тегов в тексте чата.

| Поле (`Entity.field`) | Тип | Ограничения и правила валидации |
|---|---|---|
| `OutboundDeltaEvent.sessionId` | `string` | Обязательный UUIDv4 исходной сессии хода (совпадает с `InboundVoiceTurn.targetSessionId`, не меняется при переносе колонки во время хода). |
| `OutboundDeltaEvent.turnId` | `string` | Обязательный UUIDv4 голосового хода (или активного инициированного агентом хода). |
| `OutboundDeltaEvent.kind` | `string` | Строго одно из значений: `inter_tick_progress` (межтиковый комментарий перед вызовом инструмента), `assistant_delta` (живой фрагмент финального ответа), `turn_completed` (завершение хода), `turn_failed` (ошибка рантайма). |
| `OutboundDeltaEvent.seq` | `int` | Монотонно возрастающий порядковый номер события внутри одного `turnId` (`>= 1`). |
| `OutboundDeltaEvent.text` | `string` | Чистый текст дельты или межтикового комментария без служебных голосовых тегов (`1..16000` символов для `inter_tick_progress` / `assistant_delta`; `0..200000` символов полного итогового ответа `fullText` для `turn_completed`). |

---

### `VoiceSessionControl` (Настройки голосовой сессии и слова активации)

Модель команды чтения и изменения параметров голосового режима через CLI `nearic` и MCP-действие `voiceSettings`.

| Поле (`Entity.field`) | Тип | Ограничения и правила валидации |
|---|---|---|
| `VoiceSessionControl.requestId` | `string` | Обязательный UUIDv4 идемпотентного запроса настройки. |
| `VoiceSessionControl.voiceProgress` | `string` | Трёхпозиционный режим озвучивания промежуточных шагов: `off`, `auto` (по умолчанию), `all`. |
| `VoiceSessionControl.midWorkPolicy` | `string` | Политика вброса реплик в занятого агента: `steer` (по умолчанию), `queue`, `interrupt`. |
| `VoiceSessionControl.wakeWordId` | `string` | Необязательный идентификатор слова активации из каталога сервиса (`nearic`, `claw`, `claude`, `codex`, `tamagent`; формат `^[a-z0-9_-]{2,31}$` либо пусто, если слово не меняется). |

---

## 2. Поток обработки хода в `ConnectorVoiceBridge`

```mermaid
flowchart TD
    A["Сервис: bridge.turn.deliver (turnId, sessionId, transcript, midWorkPolicy)"] --> B{"Состояние локального разговора"}
    B -->|"Ожидает ввода (idle)"| C["Старт нового хода в существующем треде (started_idle)"]
    B -->|"Выполняет шаг тула + steer"| D["Ожидание конца текущего тула -> вклейка перед следующим тиком (injected_steer)"]
    B -->|"Занят + queue"| E["Постановка в локальную очередь хода + ack queued"]
    B -->|"Занят + interrupt"| F["Штатная остановка хода + старт новой реплики (interrupted_and_started)"]
    C --> G["Потоковый съём нативных событий рантайма"]
    D --> G
    E --> G
    F --> G
    G --> H["Комментарий перед tool_call -> OutboundDeltaEvent (inter_tick_progress)"]
    G --> I["Токены ответа -> OutboundDeltaEvent (assistant_delta)"]
    G --> J["Конец хода -> OutboundDeltaEvent (turn_completed + fullText)"]
```
