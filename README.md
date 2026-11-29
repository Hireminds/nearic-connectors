# Nearic Connectors

Общий коннектор Nearic подключает поддерживаемых агентов к устройствам Nearic через Nearic Service. Первый адаптер рассчитан на Codex Desktop и удалённый Codex CLI. Оба используют одну реализацию авторизации, привязки устройства и обмена с сервисом. Адаптер получает контекст разговора и предоставляет способ установки, подходящий клиенту.

## Состояние

[Спецификации](specs/README.md) описывают сценарии первого выпуска. В PR доступны
архив удалённого CLI и диагностический плагин Codex Desktop для ревью.
[Установка и проверка сборки](distribution/INSTALL.md)

## Разработка

- [Руководство участника](CONTRIBUTING.md)
- [Карта процесса Spec Kit](docs/process/spec-kit.md)
- [Решения по реализации](docs/decisions/README.md)
- [Конституция проекта](.specify/memory/constitution.md)

Проект распространяется по [лицензии MIT](LICENSE). Лицензия исходных материалов Spec Kit находится в [`.specify/LICENSE.spec-kit`](.specify/LICENSE.spec-kit).
