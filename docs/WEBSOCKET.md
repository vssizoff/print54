# WebSocket и события устройства

REST (`GET /api/v1/device/sync`) — источник истины. WebSocket используется только
как низколатентная подсказка: при подключении и после каждого reconnect ПК обязан
вызвать REST sync. Сервер может отбросить сообщение медленному потребителю.

## Подключение

- URL: `ws(s)://<host>/api/v1/device/ws`
- Аутентификация: заголовки `X-PC-ID` и `X-PC-Credential` (как в REST).
  Credential не передаётся в query string.
- Origin не проверяется: CSRF-риск отсутствует, т.к. аутентификация идёт
  заголовками, а не cookies.
- Сервер шлёт ping каждые 20 секунд и закрывает соединение при ошибке чтения.

## Сообщения сервер → ПК

Сразу после подключения:

```json
{ "type": "connected", "server_time": "2026-12-21T23:30:00Z" }
```

Далее — события из durable outbox ПК:

```json
{
  "type": "job.available",
  "event_id": 7821,
  "job_id": "c8a5f0de-6d59-4e2c-a2e4-6b7b6e2f1d10",
  "created_at": "2026-12-21T23:30:01Z",
  "payload": {}
}
```

| `type` | Значение |
|---|---|
| `job.available` | Для ПК появилось новое подтверждённое задание |
| `job.updated` | Изменились настройки/ревизия задания |
| `job.deleted` | Задание удалено/снято |
| `job.expired` | Срок хранения истёк, файлы удалены |
| `printer.refresh` | ПК должен пересинхронизировать принтеры |
| `pc.revoked` | Доступ ПК отозван |

Поле `event_id` совпадает с `cursor` события в REST sync. Полезная нагрузка
события не заменяет загрузку задания: после `job.available` ПК вызывает
`GET /device/sync`, скачивает PDF через `GET /device/jobs/{id}/content`,
проверяет SHA-256, сохраняет на диск атомарно и только затем подтверждает
`POST /device/jobs/{id}/received`.

## Входящие сообщения ПК

Сервер игнорирует текстовые/бинарные сообщения клиента (они нужны только для
обнаружения разрыва). Все действия ПК идут через REST.

## События ПК → сервер

Офлайн-события накапливаются в локальном SQLite outbox и отправляются пачкой
`POST /api/v1/device/events/batch`:

```json
{
  "events": [
    {
      "event_id": "3a7e...",
      "idempotency_key": "claim-c8a5...",
      "job_id": "c8a5f0de-6d59-4e2c-a2e4-6b7b6e2f1d10",
      "event_type": "claim",
      "occurred_at": "2026-12-21T23:30:05Z",
      "revision": 5,
      "base_revision": 4,
      "payload": {
        "local_printer_id": "uuid",
        "local_settings": { "copies": 2 }
      }
    }
  ]
}
```

Типы: `claim`, `settings_changed`, `received`, `attempt_started`,
`attempt_status`, `delete`, `expired`. Для каждого события сервер возвращает
результат в `results[]`:

| `status` | Значение |
|---|---|
| `accepted` | Событие применено впервые |
| `duplicate_accepted` | `event_id` уже принят с тем же результатом |
| `conflict` | Конфликт ревизий/владения; `conflict` содержит оба снимка настроек |
| `duplicate_conflict` | Повтор уже принятого конфликтного события |
| `error` | Ошибка валидации/применения, см. `code`/`message` |

Для `attempt_started` результат содержит `attempt_id` принятой попытки.
Конфликт офлайн-ревизий (`OFFLINE_REVISION_CONFLICT`) не перезаписывает
серверные настройки и не меняет владельца: он выставляет `sync_conflict=true`,
сохраняет оба снимка в журнале и `claim_result`, после чего ПК обязан выполнить
сверку (новый claim с актуальной ревизией или сохранение настроек).
