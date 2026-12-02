<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-dark.svg">
  <img src="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-light.svg" alt="Nearic" width="180">
</picture>

# Nearic Connectors

Общий коннектор Nearic подключает поддерживаемых агентов к устройствам Nearic через Nearic Service. Первый адаптер рассчитан на Codex Desktop и удалённый Codex CLI. Оба используют одну реализацию авторизации, привязки устройства и обмена с сервисом. Адаптер получает контекст разговора и предоставляет способ установки, подходящий клиенту.

## Состояние

Репозиторий содержит основу разработки с GitHub Spec Kit. Сценарии первого выпуска будут описаны в [спецификациях](specs/README.md).

## Разработка

- [Руководство участника](CONTRIBUTING.md)
- [Карта процесса Spec Kit](docs/process/spec-kit.md)
- [Решения по реализации](docs/decisions/README.md)
- [Конституция проекта](.specify/memory/constitution.md)

Проект распространяется по [лицензии MIT](LICENSE). Лицензия исходных материалов Spec Kit находится в [`.specify/LICENSE.spec-kit`](.specify/LICENSE.spec-kit).
