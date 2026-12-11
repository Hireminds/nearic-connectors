<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-dark.svg">
  <img src="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-light.svg" alt="Nearic" width="180">
</picture>

# Nearic Connectors

Управляйте Nearic BOX из терминала или подключите разговор в Codex, Claude Code и OpenClaw. Один пакет `nearic` включает команды владельца и подготовку BOX по USB.

## Quick Start

<a id="владельцу-box"></a>

Если BOX новая, подключите её к Wi-Fi по QR-коду на экране и введите код привязки в [кабинете Nearic](https://nearic.ru/box). Если колонка уже [в вашем аккаунте](https://nearic.ru/devices), сразу выберите способ подключения.

| Продукт | Инструкция |
| --- | --- |
| **Nearic CLI** | [Подключить терминал на компьютере или VPS](distribution/CLI.md) |
| **Плагин Codex** | [Desktop](distribution/CODEX.md#codex-desktop) · [Codex CLI](distribution/CODEX.md#codex-cli) |
| **Плагин Claude Code** | [Установить в Claude Code](distribution/CLAUDE.md) |
| **Плагин OpenClaw** | [Подключить личный Gateway](distribution/OPENCLAW.md) |
| **Скилл Nearic** | [Добавить SKILL.md в свой проект](distribution/SKILLS.md) |

Плагины подключаются к Nearic напрямую. Установите плагин для своей площадки, подтвердите доступ в браузере и напишите **«Подключи мою Nearic BOX»**. Вход сохраняется для других разговоров этого подключения. CLI нужен для работы в терминале, переносимого скилла, фонового голосового моста (`nearic voice-bridge` / `nearic voice`) и операций по USB.

[Голосовой мост открытых разговоров (`Codex`, `Claude Code`, `OpenClaw Gateway`)](specs/003-voice-bridge/spec.md) · [Архитектурные схемы](docs/architecture/voice-bridge.md) · [Проверка облачных клиентов и ограничения](distribution/REMOTE.md#облачные-клиенты)

## Оператору

[Подготовить BOX по USB, напечатать этикетку или сбросить устройство](distribution/OPERATOR.md)

## Загрузки

[Плагины](https://github.com/Hireminds/nearic-connectors/releases/tag/runtime-v0.5.0-preview.geba9638374e8) · [CLI и переносимый скилл](https://github.com/Hireminds/nearic-connectors/releases/tag/runtime-v0.4.1-preview.g526295cc6d17)

## Разработка

- [Спецификации](specs/README.md)
- [Сборка CLI и плагинов](distribution/RUNTIME.md)
- [Проверка плагинов с Remote MCP](distribution/REMOTE.md)
- [Руководство участника](CONTRIBUTING.md)
- [Карта процесса Spec Kit](docs/process/spec-kit.md)
- [Решения по реализации](docs/decisions/README.md)
- [Конституция проекта](.specify/memory/constitution.md)

Проект распространяется по [лицензии MIT](LICENSE). Лицензия исходных материалов Spec Kit находится в [`.specify/LICENSE.spec-kit`](.specify/LICENSE.spec-kit).
