# Задачи общего коннектора Nearic

Основание — [спецификация](spec.md), [план](plan.md) и [граница сервиса](contracts/service-boundary.md).

## Общее ядро

Код и проверки T001–T002 находятся в [ревизии прототипа](https://github.com/Hireminds/nearic-connectors/tree/39a524e37f85e99d8d1ae0fd1f0271079a04afa6). Программа сквозной приёмки описана отдельно.

- [x] T001 Реализовать один HTTPS-обмен живого статуса в `internal/core/status_transport.go` и `go.mod`. Проверить совпадение `requestId`, отмену, дедлайн и различимые исходы на синтетическом стенде в `internal/core/status_transport_test.go`.
- [x] T002 Реализовать клиент OAuth Device Authorization Grant с настраиваемыми HTTPS-адресами и параметрами в `internal/core/device_authorization.go`. Проверить ожидание, замедление, отказ, истечение, отмену и выдачу разрешения на локальном HTTPS-стенде в `internal/core/device_authorization_test.go`.

Транспорт получает подготовленный запрос от вызывающей стороны. Для приёмки T001 используем локальный HTTPS и проверяем корреляционный ID из записи «Операция статуса» в [модели данных](data-model.md), обязательные поля живого ответа и сохранение отдельных исходов отказа.

Граница интеграции описана в [контракте](contracts/service-boundary.md), а сквозной прогон — в [программе проверки](quickstart.md).
