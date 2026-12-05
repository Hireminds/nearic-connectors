# Подготовка BOX для оператора

Для подготовки новой BOX нужны Mac с macOS 14 или новее, USB-кабель с передачей данных и [служебный токен оператора](https://nearic.ru/settings/tokens).

1. Установите утилиту.

   ```sh
   curl -fsSL https://raw.githubusercontent.com/Hireminds/nearic-connectors/main/install.sh | sh
   ```

2. Откройте новый терминал и выполните `nearic operator login`. Вставьте токен по запросу.
3. Подключите одну BOX по USB и выполните `nearic operator prepare --pdf label.pdf`.

Дождитесь сообщения о готовности. Этикетка сохранится в `label.pdf`. Владелец может [начать настройку Wi-Fi](../README.md#quick-start).

[Подготовка и печать](INSTALL.md#подготовка-box) · [Сброс с удалением данных](INSTALL.md#сброс-box)

[Все способы подключения](../README.md#quick-start)
