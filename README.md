<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-dark.svg">
  <img src="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-light.svg" alt="Nearic" width="180">
</picture>

# Nearic Connectors

Общий коннектор связывает существующий разговор с BOX через Nearic Service. На Linux адаптеры Codex CLI, Claude Code и OpenCode получают адрес текущего разговора и обращаются к одному ядру авторизации, регистрации каналов и обмена с устройством. Плагин Codex Desktop на Mac подключается к канальному пингу по HTTPS MCP с одним входом на профиль.

## Состояние

**Legacy.** Удалённый MCP-сервер `/connector/mcp` сохраняется для совместимости с текущим плагином Codex Desktop. Его OAuth-вход продолжает работать. Срок отключения не установлен. Для новых интеграций используйте локальный `nearic mcp` из Nearic CLI на поддерживаемых платформах.

[Спецификации](specs/README.md) описывают сценарии первого выпуска. Устанавливаемая команда `nearic` объединяет USB-подготовку и работу с BOX из разговора. Для подключения и проверки связи поставляется [общий скилл Nearic](skills/nearic/SKILL.md). Состав сборки для ревью включает Linux-коннектор и Marketplace-плагин Codex Desktop для Mac.
[Установить Nearic на Mac одной командой](distribution/INSTALL.md#установка-на-mac-одной-командой) · [Установка из артефакта CI](distribution/INSTALL.md#установка-из-артефакта-ci)

## Разработка

- [Руководство участника](CONTRIBUTING.md)
- [Карта процесса Spec Kit](docs/process/spec-kit.md)
- [Решения по реализации](docs/decisions/README.md)
- [Конституция проекта](.specify/memory/constitution.md)

Проект распространяется по [лицензии MIT](LICENSE). Лицензия исходных материалов Spec Kit находится в [`.specify/LICENSE.spec-kit`](.specify/LICENSE.spec-kit).
