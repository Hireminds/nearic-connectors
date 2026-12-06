# Claude Code и OpenClaw Gateway

Для ручной установки скачайте файлы [выпуска плагинов](../README.md#загрузки). Для Claude Code распакуйте каталог и откройте терминал рядом с папкой `nearic-catalog`.

## Claude Code

В Claude Code 2.1.337 можно сразу установить плагин из локального каталога.

```sh
claude plugin install nearic --marketplace ./nearic-catalog
```

Для проектной установки добавьте каталог и выберите проектную область.

```sh
claude plugin marketplace add ./nearic-catalog
claude plugin install nearic@nearic --scope project
```

Для запуска из папки используйте `claude --plugin-dir ./nearic-catalog/plugins/claude`. После установки откройте или возобновите разговор. Обработчик `PreToolUse` добавляет адрес текущего разговора к вызовам Nearic. На macOS он использует JavaScript for Automation, на Linux нужен Python 3. Разрешите хуки для этого плагина и [подключите чат](CLAUDE.md#подключите-чат).

## OpenClaw Gateway

Для первой установки из GitHub Releases подставьте имя опубликованного тега вместо `TAG`. Запускайте команду на хосте Gateway в нужном профиле OpenClaw. Запуск подтверждает источник GitHub и возможности расширения Nearic.

```sh
curl -fsSL https://github.com/Hireminds/nearic-connectors/releases/download/TAG/install-openclaw.sh | sh
```

Установщик сверяет SHA-256 архива со значением из выпуска и вызывает штатный установщик OpenClaw. При занятом имени `nearic` он останавливается. После установки запустите Gateway. Для работающего Gateway выполните `openclaw gateway restart`. Состояние расширения показывает `openclaw plugins inspect nearic --runtime`.

### Ручная установка и обновление

Скачайте `nearic-openclaw.tgz` и сверьте его SHA-256 с выпуском GitHub. Для локального архива OpenClaw 2026.12.3 предупреждает о происхождении. Параметр `--force` подтверждает источник и **разрешает заменить установленное расширение**. Перед обновлением проверьте текущую установку через `openclaw plugins inspect nearic`. Выполняйте команду при первой установке или когда хотите заменить эту копию. Параметр `--accept-capabilities` подтверждает возможности плагина.

```sh
openclaw plugins install --force --accept-capabilities ./nearic-openclaw.tgz
```

Перезапустите Gateway и [подключите личный чат](OPENCLAW.md). Один вход действует для всего процесса Gateway. Поддерживается личный Gateway с одним владельцем. [Ограничения доступа](REMOTE.md#граница-доверия).
