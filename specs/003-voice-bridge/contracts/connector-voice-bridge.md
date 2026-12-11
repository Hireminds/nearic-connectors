# Контракт голосового моста коннектора, адаптеров клиентов и управления `voiceSettings`

**Фича**: [spec.md](../spec.md) · **Модель данных**: [data-model.md](../data-model.md) · **Шлюз сервиса**: `nearic-service` (`specs/005-voice-channel/contracts/voice-gateway.md`)

## 1. Дуплексный протокол с сервисом (`wss://<service-host>/connector/v1/voice/bridge`)

- **Авторизация**:
  - Для локального демона `nearic`: подписанный Ed25519 запрос установки (`X-Nearic-Installation`, `X-Nearic-Timestamp`, `X-Nearic-Nonce`, `X-Nearic-Signature`) из защищённого профиля владельца (`0600`).
  - Для `OpenClaw Gateway`: проверенный OAuth Bearer-токен владельца со скоупом `nearic:sessions` и верифицированным приватным `nearicContext` (`gateway-owner` + `lifecycleRevision`).
- **Жизненный цикл**:
  1. `bridge.hello` (`Connector -> Service`) — объявляет `adapter`, список привязанных локальных разговоров (`sessionId`, `sourceKey`, `contextKey`) и фактические возможности (`voiceWakeCapable`, `steer_mid_turn`, `queue_turn`, `interrupt_turn`, `live_deltas`, `inter_tick_progress`).
  2. `bridge.turn.prewarm` (`Service -> Connector`) — проверка доступности локального сокета/процесса разговора в момент пробуждения колонки.
  3. `bridge.turn.deliver` (`Service -> Connector`) -> `bridge.turn.ack` (`Connector -> Service`) — доставка реплики владельца с фиксацией `targetSessionId` и возвратом `deliveryStatus`.
  4. `bridge.agent.event` (`Connector -> Service`) — мгновенная отправка `inter_tick_progress`, `assistant_delta`, `turn_completed` и `turn_failed` с монотонным `seq`.
  5. При коде закрытия `4401` / `4403` (`auth_revoked`) мост немедленно прекращает реконнекты и переводит статус в `auth_revoked`.

---

## 2. Привязка к рантаймам трёх целевых клиентов Итерации 1

| Клиент | Способ доставки `InboundVoiceTurn` (`idle` / `steer` / `queue` / `interrupt`) | Способ съёма `OutboundDeltaEvent` (`progress` / `delta` / `completed`) |
|---|---|---|
| **Codex (Desktop и CLI)** | Локальный JSON-RPC `Codex App Server`: `turn/start` для `idle`, mid-turn user input между шагами тулов для `steer`, отложенный `turn/start` по `turn/completed` для `queue`, `turn/interrupt` для `interrupt`. | События `item/agentMessage/delta` (если в том же тике открывается `tool_call` — `inter_tick_progress`, иначе `assistant_delta`) и `turn/completed`. |
| **Claude Code** | Двусторонний JSON-поток `--input-format stream-json --output-format stream-json --resume <id>`: запись `user` фрейма в stdin между шагами инструментов (`steer`), после `result` (`queue`) либо сигнал отмены текущего хода (`interrupt`). | Потоковые блоки `stream_event` (`content_block_delta` -> `assistant_delta`, текстовый блок перед `tool_use` -> `inter_tick_progress`, финальный `result` -> `turn_completed`). |
| **OpenClaw Gateway** | Плагин `distribution/remote/openclaw/index.mjs`: проверка `privateSession` и `lifecycleRevision` владельца, подача реплики в существующий `sessionId` (`steer` / `queue` / `abort`). | Подписка `api.agent.events.registerAgentEventSubscription` на потоки `assistant`, `tool` и `lifecycle` (`end`, `error`). |

На чисто облачных поверхностях без локального демона или персонального `OpenClaw Gateway` адаптер публикует `voiceWakeCapable: false` (`FR-008`).

---

## 3. Команды CLI и действие MCP `voiceSettings`

### 3.1. CLI `nearic`

- `nearic voice-bridge [--daemon]` — запуск/проверка фонового голосового моста для привязанных локальных сессий профиля владельца.
- `nearic voice [--progress off|auto|all] [--policy steer|queue|interrupt] [--wake-word nearic|claw|claude|codex|tamagent]` — чтение и обновление голосовых настроек текущей привязанной сессии и колонки.

### 3.2. Действие MCP (`nearic`)

- В существующем наборе действий сессии добавляется опциональное действие настройки `voiceSettings` (`voiceProgress`, `midWorkPolicy`, `wakeWordId`).
- **Инвариант чистого чата (`FR-005`, `FR-009`)**: обычный ответ агента **не вызывает** никаких инструментов Nearic и **не содержит** тегов `[voice]`. Инструмент `voiceSettings` вызывается только тогда, когда владелец попросил изменить режим озвучки/имя активации или когда агент в режиме `auto` осознанно переключает детализацию прогресса перед нетипично долгой операцией.
