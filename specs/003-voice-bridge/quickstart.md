# Сценарии проверки и запуска: Голосовой мост живых разговоров агента

**Фича**: [spec.md](spec.md) · **План**: [plan.md](plan.md) · **Контракт**: [contracts/connector-voice-bridge.md](contracts/connector-voice-bridge.md)

## 1. Предварительные условия

- Go `1.22+` (рабочий тулчейн стенда `1.27.x`), Python `3.11+` и Node.js `22.x` (для проверки плагина `OpenClaw Gateway`).
- Фикстуры рантаймов в `tests/fixtures/` (`desktop-app-server.py`, `claude-runtime.py`, `openclaw-gateway.py`) для детерминированных контрактных прогонов и установленные клиенты `Codex`, `Claude Code`, `OpenClaw` для живой приёмки.

---

## 2. Модульные и интеграционные проверки моста на трёх клиентах

```bash
go test ./internal/core/... ./internal/codex/... ./internal/claude/... ./cmd/...
python3 -B -m unittest tests/cli/test_cli.py tests/cli/test_voice_bridge.py -v
```

Проверка целостности SDD-процесса и `tasks.md`:

```bash
python3 scripts/spec-kit-task-state.py
python3 -B -m unittest discover -s tests/process
```

---

## 3. Ключевые проверочные сценарии (`SC-001 .. SC-004`)

1. **Изоляция целевого разговора без касания клавиатуры (`US1`, `SC-001`)**:
   - Открыть два разговора `A` и `B` в одном проекте для `Codex`, `Claude Code` и `OpenClaw Gateway`; привязать к колонке только разговор `A`.
   - Отправить через `bridge.turn.deliver` голосовую реплику: убедиться, что она появилась строго в истории разговора `A`, разговор `B` не получил ни одного события, а при переносе колонки на `B` посреди хода завершение начатого хода остаётся за `A`.
2. **Вброс `steer` («между тиками»), `queue`, `interrupt` и контекст `Barge-in` (`US2`, `SC-003`)**:
   - Запустить задачу из `3` последовательных вызовов инструментов и подать голосовое уточнение во время шага `1` при `midWorkPolicy = steer`: шаг `1` завершается без ошибки, а шаг `2` уже получает уточнение владельца.
   - Повторить проверку с `midWorkPolicy = queue` (возвращается `deliveryStatus = queued`, реплика исполняется после шага `3`) и `interrupt` (активный ход немедленно останавливается).
   - Подать `bridge.turn.deliver` с `interruptedContext` (`spokenPrefix`, `playedMs`): убедиться, что агент получает точную границу реально услышанных слов.
3. **Поток дельт с `0` лишних раундов LLM и чистой историей чата (`US3`, `SC-002`, `SC-004`)**:
   - Замерить задержку пересылки реплики в локальный рантайм и первой ответной дельты обратно в шлюз (`< 50 мс` локальных накладных расходов, `0` дополнительных вызовов MCP-тулов).
   - Проверить разделение `inter_tick_progress` (комментарий перед вызовом инструмента) и `assistant_delta`, обязательный финальный `turn_completed` и полное отсутствие тегов `[voice]` в истории чата всех трёх клиентов.
4. **Управление `voiceSettings`, честные capabilities и синхронность `SKILL.md` (`US4`)**:
   - Переключить `voice_progress` (`off / auto / all`), `midWorkPolicy` и `wakeWordId` (`nearic`, `claw`, `claude`, `codex`, `tamagent`) через `nearic voice` и MCP `voiceSettings`.
   - Проверить `voiceWakeCapable = false` на поверхности без фонового моста и идентичность правил голосового общения во всех файлах `SKILL.md`.
