<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-dark.svg">
  <img src="https://raw.githubusercontent.com/Hireminds/nearic-design-system/main/assets/brand/nearic-light.svg" alt="Nearic" width="180">
</picture>

# Nearic Connectors

Подключите свою Nearic BOX к разговору в Codex, Claude Code или OpenClaw.

## Quick Start

**[Подключить мою колонку](#владельцу-box)** · **[Установить Nearic CLI](distribution/CLI.md)** · **[Подготовить колонку по USB](#оператору)**

### Владельцу BOX

Если колонка новая, подключите её к Wi-Fi по QR-коду на экране. Введите код привязки в [кабинете Nearic](https://nearic.ru/box). Если BOX уже есть в [ваших устройствах](https://nearic.ru/devices), сразу выберите клиент.

**1. Установите один плагин** там, где работает агент. Поддерживаются macOS и Linux на ARM64 и x86-64. Плагин сам загрузит Nearic CLI. Для работы без плагина откройте [инструкцию для терминала и установки скилла в проект](distribution/CLI.md).

<details>
<summary><strong>Codex Desktop</strong></summary>

1. Откройте **Плагины → Добавить → Добавить маркетплейс**.
2. Укажите `https://github.com/Hireminds/nearic-connectors.git`.
3. Найдите **Nearic** и нажмите **+**. Плагин появится в установленных.

Если приложение просит папку, [скачайте каталог](https://github.com/Hireminds/nearic-connectors/releases/download/runtime-v0.2.0-preview.gf9acab8533c2/nearic-catalog.tar.gz), распакуйте и выберите папку `nearic-catalog`.

</details>

<details>
<summary><strong>Codex CLI</strong></summary>

```sh
codex plugin marketplace add Hireminds/nearic-connectors
codex plugin add nearic@nearic
```

Вернитесь в нужный разговор. Если он уже был открыт, перезапустите Codex и возобновите его.

</details>

<details>
<summary><strong>Claude Code</strong></summary>

```sh
claude plugin install nearic --marketplace Hireminds/nearic-connectors
```

Откройте или возобновите разговор в Claude Code. [Другие способы установки](distribution/AGENT-ADAPTERS.md#claude-code).

</details>

<details>
<summary><strong>OpenClaw</strong></summary>

Для личного Gateway одного владельца. Выполните команду на машине с Gateway. Установщик проверит архив и подтвердит разрешения плагина.

```sh
curl -fsSL https://raw.githubusercontent.com/Hireminds/nearic-connectors/main/install-openclaw.sh | sh
```

Запустите Gateway. Если он уже работает, выполните `openclaw gateway restart`. Откройте личный чат владельца. [Требования и ручная установка](distribution/AGENT-ADAPTERS.md#openclaw-gateway).

</details>

**2. Напишите в нужном чате** «Подключи мою Nearic BOX».

**3. Подтвердите вход.** При первом подключении агент даст ссылку. Откройте её на телефоне или компьютере, войдите в Nearic, сверьте код и нажмите **Разрешить**. Если колонок несколько, выберите нужную в чате.

Готово, когда агент назвал вашу BOX. Если чат закрылся, вернитесь в него и напишите «Продолжи подключение Nearic». Голосовой разговор останется как был.

### Оператору

Для подготовки новой BOX нужны Mac с macOS 14 или новее, USB-кабель с передачей данных и [служебный токен оператора](https://nearic.ru/settings/tokens).

1. Установите утилиту.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/Hireminds/nearic-connectors/main/install.sh | sh
   ```

2. Откройте новый терминал и выполните `nearic operator login`. Вставьте токен по запросу.
3. Подключите одну BOX по USB и выполните `nearic operator prepare --pdf label.pdf`.

Дождитесь сообщения о готовности. Этикетка сохранится в `label.pdf`. Владелец может [начать настройку Wi-Fi](#владельцу-box).

[Подготовка и печать](distribution/INSTALL.md#подготовка-box) · [Сброс с удалением данных](distribution/INSTALL.md#сброс-box)

## Справка

Для проверки связи попросите «Проверь связь с BOX». Агент запросит свежий ответ с версией прошивки. Если ссылка устарела, попросите агента начать вход заново.

[Плагины](distribution/AGENT-ADAPTERS.md) · [Nearic CLI](distribution/CLI.md) · [Прежние подключения и диагностика](distribution/INSTALL.md) · [Спецификации](specs/README.md)

[Выпуск и файлы для скачивания](https://github.com/Hireminds/nearic-connectors/releases/tag/runtime-v0.2.0-preview.gf9acab8533c2)

## Разработка

- [Сборка CLI и плагинов](distribution/RUNTIME.md)
- [Руководство участника](CONTRIBUTING.md)
- [Карта процесса Spec Kit](docs/process/spec-kit.md)
- [Решения по реализации](docs/decisions/README.md)
- [Конституция проекта](.specify/memory/constitution.md)

Проект распространяется по [лицензии MIT](LICENSE). Лицензия исходных материалов Spec Kit находится в [`.specify/LICENSE.spec-kit`](.specify/LICENSE.spec-kit).
