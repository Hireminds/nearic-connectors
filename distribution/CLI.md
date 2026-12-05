# Nearic CLI

Установите CLI, если хотите войти в Nearic из терминала или добавить скилл в свой проект. [Плагины Codex, Claude Code и OpenClaw](../README.md#quick-start) загружают CLI сами.

## Quick Start

Понадобятся macOS или Linux (ARM64 или x86-64), Bash или Zsh и [BOX в вашем аккаунте](https://nearic.ru/devices).

### 1. Установите CLI

Выполните на компьютере, где работает агент. Если агент на VPS, подключитесь к нему по SSH.

```sh
source <(curl -fsSL https://raw.githubusercontent.com/Hireminds/nearic-connectors/main/install-runtime.sh) install
```

Установщик выведет версию и команду входа. Если имя `nearic` занято, используйте `nearic-runtime` во всех командах ниже.

### 2. Войдите

```sh
nearic login
```

Откройте ссылку из терминала на любом устройстве. Войдите в аккаунт владельца BOX, сверьте код и нажмите **Разрешить**.

Когда в терминале появится `Nearic connected.`, вход завершён. Чтобы подключить чат без плагина, [добавьте скилл в проект](SKILLS.md).

## Команды

В обычном терминале доступны `nearic login`, `nearic --version` и `nearic --help`.

Следующие команды агент выполняет в контексте чата. Если запустить их в отдельном терминале, CLI может вернуть `context_unverified`, поскольку ему неизвестен разговор.

| Команда | Действие |
| --- | --- |
| `nearic connect` | Подключить текущий чат к BOX |
| `nearic continue` | Продолжить начатую операцию |
| `nearic cancel` | Отменить ожидание |
| `nearic ping` | Запросить версию прошивки и время работы BOX без звука |

Для интеграции с Codex команда `nearic mcp` запускает локальный MCP-сервер. Плагин запускает его автоматически.

## Обновление и удаление

Для обновления повторите команду установки.

Удалить команду CLI можно в Bash или Zsh.

```sh
source <(curl -fsSL https://raw.githubusercontent.com/Hireminds/nearic-connectors/main/install-runtime.sh) --uninstall
```

Профиль, разрешение на доступ и файлы для плагинов сохранятся.

Для прошивки по USB есть отдельная [инструкция оператора](OPERATOR.md).
