# API и протокол взаимодействия

**Версия:** 1.0  
**Принцип:** REST — источник истины; WebSocket — сигнал о новых событиях, не транспорт единственной копии задания.

## 1. Общие правила

- Base path: `/api/v1`.
- JSON UTF-8; даты UTC ISO-8601.
- Все ID сущностей — UUID; Telegram ID — int64.
- Все изменения задания защищены `revision` (optimistic concurrency).
- Все операции, повторяемые после таймаута, принимают `Idempotency-Key`.
- Большие PDF передаются потоковым HTTP body, а не base64 в JSON.
- API не выдаёт пользовательские права по данным, переданным клиентом. Telegram identity определяется только из валидированного `initData`.
- Ошибки имеют единый формат.

Пример ошибки:

```json
{
  "error": {
    "code": "CONTROL_ALREADY_TRANSFERRED",
    "message": "Настройки задания уже переданы ПК печати",
    "details": {},
    "request_id": "01J..."
  }
}
```

Основные коды: `UNAUTHORIZED`, `FORBIDDEN`, `USER_PENDING`, `USER_BLOCKED`, `FILE_TOO_LARGE`, `UNSUPPORTED_FILE`, `CONVERSION_FAILED`, `PRINTER_UNAVAILABLE`, `CAPABILITIES_STALE`, `CONTROL_ALREADY_TRANSFERRED`, `REVISION_CONFLICT`, `JOB_EXPIRED`, `JOB_TERMINAL`, `PC_REVOKED`, `LEASE_ACTIVE`, `VALIDATION_ERROR`.

## 2. Каналы аутентификации

### 2.1. Telegram Mini App

1. Mini App читает `Telegram.WebApp.initData`.
2. Отправляет исходную строку в `POST /api/v1/miniapp/auth`.
3. Сервер проверяет HMAC-подпись способом Telegram, поле `auth_date` и допустимое время жизни данных (начально 5 минут, конфигурируется).
4. Сервер извлекает Telegram ID из проверенного объекта, проверяет статус пользователя и выдаёт короткоживущую сессию (например, подписанный access token на 10 минут).
5. Все последующие Mini App запросы используют `Authorization: Bearer ...`.

Не использовать `initDataUnsafe` как доказательство личности. Не принимать `telegram_id` из body для выбора владельца задания.

### 2.2. ПК печати

- При первичной регистрации ПК отправляет одноразовый токен.
- Сервер атомарно помечает токен использованным и создаёт `print_node`.
- ПК генерирует случайный индивидуальный секрет и получает подтверждение/credential согласно протоколу регистрации.
- Сервер хранит хэш секрета; ПК хранит оригинал в защищённом системном хранилище или файле с ограниченными правами.
- Все REST и WebSocket запросы устройства аутентифицируются его индивидуальным credential.
- При отзыве ПК сервер отвергает последующие запросы и перестаёт выдавать задания.

Обычный HTTPS обязателен для публичных сетей. HTTP допустим только при явном разрешении в конфигурации и в доверенной сети/VPN: секрет устройства и документы в HTTP могут быть перехвачены.

## 3. Mini App API

### 3.1. `POST /api/v1/miniapp/auth`

Body:

```json
{ "init_data": "query_id=...&user=...&auth_date=...&hash=..." }
```

Response:

```json
{
  "access_token": "...",
  "expires_in": 600,
  "user": { "telegram_id": 123456789, "status": "approved" }
}
```

Если пользователь `pending` или `blocked`, возвращать понятную ошибку, а не создавать сессию.

### 3.2. `GET /api/v1/miniapp/printers`

Возвращает только опубликованные принтеры. Офлайн ПК и принтеры с последним известным снимком остаются в ответе:

```json
{
  "items": [
    {
      "printer_id": "uuid",
      "printer_name": "HP LaserJet",
      "pc_id": "uuid",
      "pc_name": "Кабинет 101",
      "pc_status": "offline",
      "printer_status": "unknown",
      "capabilities_hash": "sha256:...",
      "capabilities": {}
    }
  ]
}
```

В Mini App подпись выбора: `printer_name — pc_name`. Для офлайн-устройства показывается соответствующая пометка, но выбор не блокируется.

### 3.3. `GET /api/v1/miniapp/jobs/{job_id}`

Проверяет, что задание принадлежит текущему Telegram ID. Возвращает status, revision, owner, settings, доступность редактирования и printer summary.

### 3.4. `GET /api/v1/miniapp/jobs/{job_id}/preview`

Потоковый ответ `application/pdf` или временный URL с коротким TTL. Доступ только владельцу задания и только пока PDF существует.

### 3.5. `PUT /api/v1/miniapp/jobs/{job_id}/settings`

Body:

```json
{
  "expected_revision": 4,
  "printer_id": "uuid",
  "capabilities_hash": "sha256:...",
  "settings": {
    "copies": 2,
    "pages": { "mode": "all", "ranges": [] },
    "duplex": "two-sided-long-edge",
    "media_size_id": "iso_a4_210x297mm",
    "vendor_options": {}
  }
}
```

Сервер проверяет владение, ревизию, соответствие принтера/ПК и настройки по snapshot возможностей. Если ПК уже получил задание и офлайн/lease истёк, редактирование блокируется до синхронизации, чтобы не создавать split-brain. Успех увеличивает `revision`.

### 3.6. `POST /api/v1/miniapp/jobs/{job_id}/confirm`

Фиксирует окончательные настройки, переводит `awaiting_configuration → queued`, отправляет задание в очередь доставки ПК и создаёт сообщение Telegram с кнопкой `Изменить`. Операция идемпотентна. После confirm сохраняет настройки как последние предпочтения пользователя для выбранного принтера; при следующем задании они предлагаются только при совпадающем capability hash и проходят повторную проверку.

### 3.7. `DELETE /api/v1/miniapp/jobs/{job_id}`

Разрешено только до подтверждённого получения ПК и только пока задание не передано в печать. После `received` сервер возвращает `409`; пользователь удаляет его на ПК.

## 4. API регистрации и синхронизации ПК

### 4.1. `POST /api/v1/device/enroll`

Body содержит одноразовый enrollment token и публичные/диагностические сведения (platform, hostname, agent version). Токен одноразовый, срок действия — 24 часа. После обмена устройство получает UUID и персональный credential.

### 4.2. `POST /api/v1/device/heartbeat`

Вызывается каждые 15 секунд. Передаёт версию агента, системное время, статус службы и локальный sync cursor. Ответ содержит серверное время, `lease_until`, рекомендуемый интервал heartbeat и актуальные флаги.

Начальные параметры: heartbeat 15 секунд, lease 45 секунд. Значения конфигурируемы, но должны быть согласованы клиентом и сервером.

### 4.3. `POST /api/v1/device/printers/sync`

Полная или инкрементальная публикация списка принтеров:

- `os_printer_key`;
- `system_name`;
- `display_name`;
- `published`;
- `installed`;
- состояние;
- capability schema/version/hash и JSON snapshot.

Локальное отображаемое имя имеет приоритет; сервер не должен перезаписывать его данными ОС. Настройка публикации выполняется только локально.

### 4.4. `GET /api/v1/device/sync?cursor={cursor}`

Возвращает серверные события после cursor, актуальные задания для данного ПК и команды удаления/обновления. Ответ должен быть достаточен для восстановления после долгого офлайна. После успешного применения клиент отправляет ACK последнего cursor.

События включают `job.available`, `job.deleted`, `job.expired`, `job.updated`, `printer.refresh`, `pc.revoked` и системные уведомления.

### 4.5. `GET /api/v1/device/jobs/{job_id}`

Возвращает метаданные назначенного ПК задания, его revision, status, settings, owner, expires_at и hashes. Нельзя получить задание, назначенное другому ПК.

### 4.6. `GET /api/v1/device/jobs/{job_id}/content`

Потоковая загрузка нормализованного PDF. Клиент проверяет SHA-256, сохраняет файл на диск, делает fsync и только затем подтверждает получение.

### 4.7. `POST /api/v1/device/jobs/{job_id}/received`

ACK получения:

```json
{
  "idempotency_key": "uuid",
  "revision": 5,
  "pdf_sha256": "...",
  "local_storage_confirmed": true
}
```

Сервер переводит задание `queued → received`. Повторный ACK с тем же ключом безопасен.

### 4.8. `POST /api/v1/device/jobs/{job_id}/claim`

Атомарная передача владельца настроек `telegram → pc`. Body содержит `expected_revision` и idempotency key. Если пользователь успел изменить задание, операция возвращает конфликт; ПК должен обновить snapshot и попросить оператора повторить действие.

Офлайн claim записывается в SQLite/outbox вместе с `base_revision` и синхронизируется после reconnect. Локально он разрешён только по правилам connection lease. Если серверная revision успела измениться до истечения lease, сервер возвращает/фиксирует `OFFLINE_REVISION_CONFLICT`, устанавливает `sync_conflict=true`, сохраняет обе версии и требует сверки на ПК; не использовать last-write-wins.

### 4.9. `PUT /api/v1/device/jobs/{job_id}/settings`

Доступно только после claim. Содержит `expected_revision`, фактический `printer_id`, новый capability hash и полностью валидированные настройки. Смена принтера допускается только на опубликованный принтер того же ПК. Несовместимые настройки сбрасываются на default нового принтера до отправки формы.

### 4.10. Запуск и результат печати

`POST /api/v1/device/jobs/{job_id}/attempts` создаёт новую попытку с уникальным idempotency key и immutable `settings_snapshot`.

`PATCH /api/v1/device/jobs/{job_id}/attempts/{attempt_id}` обновляет status, OS job ID, время передачи спулеру, прогресс/результат и безопасную диагностическую информацию.

Переход `received|failed → printing` допустим только после явного нажатия «Напечатать» в GUI. Автоматический retry запрещён.

### 4.11. Удаление на ПК

`DELETE /api/v1/device/jobs/{job_id}` удаляет локальное задание и запрашивает серверное удаление активных файлов. Запрос идемпотентен. При офлайне локально удаляются файлы, событие ставится в outbox; сервер синхронизирует удаление при reconnect.

### 4.12. `POST /api/v1/device/events/batch`

Принимает накопленные локальные события. Для каждого события обязателен уникальный `event_id`, `job_id`, `event_type`, локальная временная метка, revision и payload. Сервер подтверждает уже принятые event IDs и возвращает конфликты отдельно. Не выполнять слепое last-write-wins для настроек.

## 5. WebSocket

Endpoint: `/api/v1/device/ws`.

Используется для низколатентных уведомлений:

```json
{ "type": "job.available", "event_id": 7821, "job_id": "uuid" }
```

WebSocket не передаёт единственную копию документа и не является гарантированной очередью. При подключении и после reconnect ПК вызывает REST sync. При disconnect клиент делает reconnect с exponential backoff + jitter.

WebSocket аутентифицируется credential устройства через защищённый handshake. Токены не помещать в URL query string, чтобы они не попадали в access logs.

## 6. Внутренние Telegram/admin операции

Административные действия выполняются обработчиками callback/query бота и вызывают внутренние application services, а не отдельную внешнюю admin API.

Функции меню:

- просмотр/поиск пользователей и их статуса;
- одобрение, блокировка, разблокировка;
- включение/выключение авторизации;
- список ПК и статусы;
- генерация одноразового токена регистрации ПК (24 часа, одно использование);
- отзыв доступа ПК;
- переименование ПК;
- просмотр всех заданий, ошибок и статистики количества заданий/страниц/копий;
- удаление ожидающего задания.

Название принтера меняется только локально на ПК. Администратор не может менять отображаемое имя принтера через Telegram.

## 7. Формат возможностей принтера

Минимальная схема:

```json
{
  "schema_version": 1,
  "adapter": "windows-printcapabilities",
  "capability_hash": "sha256:...",
  "defaults": { "media_size_id": "iso_a4_210x297mm" },
  "standard": {
    "media_sizes": [{ "id": "iso_a4_210x297mm", "label": "A4", "width_um": 210000, "height_um": 297000 }],
    "duplex_modes": ["one-sided", "two-sided-long-edge"],
    "color_modes": ["monochrome", "color"],
    "qualities": [],
    "input_trays": [],
    "max_copies": 99,
    "n_up_values": [1, 2, 4]
  },
  "vendor_options": [
    {
      "id": "vendor.eco_mode",
      "label": "Экономия тонера",
      "type": "boolean",
      "default": false,
      "advanced": true
    }
  ]
}
```

Пример иллюстративный: реальные допустимые параметры не хардкодятся по этому примеру, а формируются адаптером. Число копий и значения должны браться из драйвера.

## 8. Telegram Bot API и Mini App

- Бот использует long polling, чтобы не требовать отдельного webhook endpoint.
- Для файла больше 20 МБ бот отвечает, что размер превышен; максимальный размер первой версии — 20 МБ.
- Mini App открывается через кнопку `web_app` в личном чате.
- После подтверждения Mini App вызывает сервер, затем `Telegram.WebApp.close()`. Бот отправляет/обновляет сообщение с кнопкой `Изменить`.
- Содержимое `initData` проверяется на backend по правилам Telegram.
- В Mini App не хранить bot token и секреты ПК.

## 9. Повторные запросы и транзакции

- ACK получения и event batch: идемпотентны по `event_id`/idempotency key.
- Claim: только одна транзакция может поменять owner.
- Изменение настроек: optimistic concurrency через `revision`.
- Запуск печати: каждый операторский запуск создаёт новую попытку, но повтор запроса с тем же idempotency key не должен создать вторую физическую печать.
- Фоновая очистка файлов: повторяемая операция.
- Telegram уведомления: outbox с idempotency key.

## 10. Источники

- Telegram Mini Apps: https://core.telegram.org/bots/webapps
- Telegram Bot API: https://core.telegram.org/bots/api
- Podman Compose: https://docs.podman.io/en/stable/markdown/podman-compose.1.html
