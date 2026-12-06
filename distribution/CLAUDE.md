# Nearic для Claude Code

Понадобится [BOX в вашем аккаунте](https://nearic.ru/devices). Выберите один способ установки.

## Claude Desktop

1. Откройте **Code** на своём компьютере и перейдите в **Customize → Plugins**.
2. В **Add marketplace** укажите `Hireminds/nearic-connectors` и нажмите **Sync**. Если каталог уже добавлен, обновите его.
3. Установите **Nearic** и откройте разговор в **Code**.

Плагин использует локальный обработчик Claude Code для определения текущего чата. Поддержка облачного Code, Chat и Cowork проверяется отдельно.

## Claude Code в терминале

```sh
claude plugin install nearic --marketplace Hireminds/nearic-connectors
```

## Подключите чат

Напишите **«Подключи мою Nearic BOX»** и подтвердите доступ в браузере. Если приглашения нет, откройте `/mcp`, выберите `plugin:nearic:nearic` и войдите. В терминале также доступна команда `claude mcp login plugin:nearic:nearic`.

Если колонок несколько, выберите нужную. В других чатах того же подключения вход сохраняется.

[Установка для проекта или из папки](AGENT-ADAPTERS.md#claude-code) · [Все способы подключения](../README.md#quick-start)
