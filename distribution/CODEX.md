# Nearic для Codex

Подойдёт [BOX в вашем аккаунте](https://nearic.ru/devices). Выберите один способ установки.

## Codex Desktop

1. Откройте **Плагины → Добавить → Добавить маркетплейс**.
2. Вставьте `https://github.com/Hireminds/nearic-connectors.git`. Если каталог уже есть, обновите его.
3. Установите **Nearic** и подтвердите вход в браузере, когда Codex предложит подключение.

Если приложение просит папку, [скачайте каталог](https://github.com/Hireminds/nearic-connectors/releases/download/runtime-v0.5.0-preview.geba9638374e8/nearic-catalog.tar.gz), распакуйте и выберите папку `nearic-catalog`.

## Личное подключение ChatGPT Web и штатное окно входа в Codex

До публикации в общем каталоге OpenAI зарегистрируйте `https://nearic.ru/connector/mcp` на своём аккаунте в **ChatGPT → Плагины → + → Добавить пользовательский сервер MCP** (OAuth, право `nearic:sessions`) и сохраните как плагин. Полученный идентификатор `asdk_app_...` можно записать в `distribution/remote/codex/openai-app.json` (или передать `--openai-app-id` при упаковке), чтобы пакет включал `.app.json` и поднимал штатное окно **«Подключить Nearic»** при установке (`ON_INSTALL`) с общим облачным доступом в ChatGPT и Codex.

## Codex CLI

```sh
codex plugin marketplace add Hireminds/nearic-connectors
codex plugin add nearic@nearic
```

Если нужен вход, выполните `codex mcp login nearic` и подтвердите доступ в браузере. Возобновите разговор после перезапуска Codex.

## Подключите чат

Напишите **«Подключи мою Nearic BOX»**. Если Codex предлагает войти, подтвердите доступ. Если колонок несколько, выберите нужную.

В другом разговоре того же подключения вход сохраняется. Для проверки попросите **«Проверь связь с BOX»**. Колонка отвечает без звука.

[Проверка подключения](REMOTE.md) · [Все способы подключения](../README.md#quick-start)
