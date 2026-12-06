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

Выпущенные плагины сами загружают Nearic CLI. После установки напишите **«Подключи мою Nearic BOX»** или **«Проверь связь с BOX»**. Если нужен вход, агент пришлёт ссылку. Сверьте код и подтвердите доступ в браузере.

## Оператору

[Подготовить BOX по USB, напечатать этикетку или сбросить устройство](distribution/OPERATOR.md)

[Скачать файлы выпуска](https://github.com/Hireminds/nearic-connectors/releases/tag/runtime-v0.4.1-preview.g526295cc6d17)

## Разработка

- [Спецификации](specs/README.md)
- [Сборка CLI и плагинов](distribution/RUNTIME.md)
- [Проверка кандидатов с Remote MCP](distribution/REMOTE.md)
- [Руководство участника](CONTRIBUTING.md)
- [Карта процесса Spec Kit](docs/process/spec-kit.md)
- [Решения по реализации](docs/decisions/README.md)
- [Конституция проекта](.specify/memory/constitution.md)

Проект распространяется по [лицензии MIT](LICENSE). Лицензия исходных материалов Spec Kit находится в [`.specify/LICENSE.spec-kit`](.specify/LICENSE.spec-kit).
