# Nearic Connectors

Общий коннектор связывает существующий разговор с BOX через Nearic Service. На Linux адаптеры Codex CLI, Claude Code и OpenCode получают адрес текущего разговора и обращаются к одному ядру авторизации, регистрации каналов и обмена с устройством. Для Codex Desktop на Mac поставляется диагностический плагин.

## Состояние

[Спецификации](specs/README.md) описывают сценарии первого выпуска. Устанавливаемая команда `nearic` объединяет USB-подготовку и работу с BOX из разговора. Для подключения и проверки связи поставляется [общий скилл Nearic](skills/nearic/SKILL.md). Состав сборки для ревью включает Linux-коннектор и диагностический плагин Codex Desktop для Mac.
[Установка и проверка сборки](distribution/INSTALL.md)

## Разработка

- [Руководство участника](CONTRIBUTING.md)
- [Карта процесса Spec Kit](docs/process/spec-kit.md)
- [Решения по реализации](docs/decisions/README.md)
- [Конституция проекта](.specify/memory/constitution.md)

Проект распространяется по [лицензии MIT](LICENSE). Лицензия исходных материалов Spec Kit находится в [`.specify/LICENSE.spec-kit`](.specify/LICENSE.spec-kit).
