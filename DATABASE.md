# Модель данных PostgreSQL и SQLite

**Версия:** 1.0  
**Основной принцип:** PostgreSQL хранит глобальное состояние, SQLite на каждом ПК — локальную очередь, кэш файлов и события, возникшие офлайн.

## 1. Общие правила

- UUIDv7 или UUIDv4 для сущностей заданий, ПК и принтеров.
- Telegram ID хранить как `BIGINT`, не как `INT`.
- Времена хранить в `TIMESTAMPTZ` в UTC.
- Большие файлы не хранить в PostgreSQL: только случайные storage keys и метаданные.
- Статусы хранить в `TEXT` с CHECK constraints либо PostgreSQL enum; предпочтительнее `TEXT + CHECK`, чтобы упрощать миграции.
- Для полей настроек и возможностей использовать `JSONB`, но часто используемые фильтры (status, user, pc, timestamps) хранить отдельными колонками.
- Изменения статусов и владельца настроек должны выполняться транзакциями.
- `print_job_events` и локальный outbox — append-only; не перезаписывать события задним числом.
- Каждая операция, способная повториться после сетевого сбоя, должна принимать idempotency key.

## 2. Сущности PostgreSQL

### 2.1. `users`

| Поле | Тип | Описание |
|---|---|---|
| `telegram_id` | BIGINT PK | Уникальный Telegram ID |
| `username` | TEXT NULL | Текущий username, только отображение |
| `first_name` | TEXT NULL | Имя из Telegram |
| `last_name` | TEXT NULL | Фамилия из Telegram |
| `status` | TEXT | `pending`, `approved`, `blocked` |
| `created_at` | TIMESTAMPTZ | Первое появление |
| `updated_at` | TIMESTAMPTZ | Последнее обновление |
| `last_seen_at` | TIMESTAMPTZ NULL | Последнее взаимодействие |
| `auto_approved` | BOOLEAN NOT NULL DEFAULT FALSE | `TRUE`, если доступ одобрен автоматически при выключенной авторизации; сбрасывается при ручном изменении статуса администратором |

Индексы: `(status, created_at)`, `username` (неуникальный, при необходимости trigram).

При каждом update синхронизировать username/имя, но никогда не использовать их как ключ пользователя.

### 2.2. `system_settings`

| Поле | Тип | Описание |
|---|---|---|
| `key` | TEXT PK | Например `authorization_enabled` |
| `value` | JSONB | Значение |
| `updated_at` | TIMESTAMPTZ | Изменение |
| `updated_by_admin_id` | BIGINT NULL | Telegram ID администратора |

Список администраторов остаётся в конфигурации сервера, а не в БД. Настройка авторизации хранится в БД, чтобы переключение через Telegram переживало перезапуск.

При первом запуске `authorization_enabled` инициализируется из конфигурации, если запись ещё отсутствует.

### 2.3. `print_nodes`

| Поле | Тип | Описание |
|---|---|---|
| `id` | UUID PK | Идентификатор ПК |
| `display_name` | TEXT | Название ПК, показывается пользователю рядом с принтером |
| `platform` | TEXT | `windows`, `linux` |
| `os_release` | TEXT NULL | Диагностическая информация |
| `agent_version` | TEXT NULL | Версия службы |
| `credential_hash` | TEXT | Хэш индивидуального секрета ПК |
| `status` | TEXT | `online`, `offline`, `revoked`, `unknown` |
| `last_seen_at` | TIMESTAMPTZ NULL | Последний heartbeat |
| `lease_until` | TIMESTAMPTZ NULL | Конец срока действительности соединения |
| `last_sync_cursor` | BIGINT | Последний подтверждённый cursor событий |
| `created_at` | TIMESTAMPTZ | Регистрация |
| `updated_at` | TIMESTAMPTZ | Изменение |
| `revoked_at` | TIMESTAMPTZ NULL | Отзыв доступа |

`credential_hash` хранит только криптографический хэш случайного секрета. При отзыве ПК сервер прекращает выдавать задания и принимать события от него.

### 2.4. `printers`

| Поле | Тип | Описание |
|---|---|---|
| `id` | UUID PK | Уникальный ID публикации принтера |
| `pc_id` | UUID FK → print_nodes | Владелец системной очереди |
| `os_printer_key` | TEXT | Стабильный идентификатор очереди в ОС |
| `system_name` | TEXT | Имя из ОС |
| `display_name` | TEXT | Локальное отображаемое имя; меняется на ПК |
| `published` | BOOLEAN | Доступен для новых заданий |
| `installed` | BOOLEAN | Присутствует в ОС при последней синхронизации |
| `os_state` | TEXT NULL | Сырое/нормализованное состояние ОС |
| `capabilities_schema_version` | INTEGER | Версия формата возможностей |
| `capabilities_hash` | TEXT | Хэш снимка возможностей |
| `capabilities` | JSONB | Структурированный снимок возможностей |
| `last_seen_at` | TIMESTAMPTZ | Последняя синхронизация |
| `created_at` | TIMESTAMPTZ | Первое обнаружение |
| `updated_at` | TIMESTAMPTZ | Обновление |

Ограничение: `UNIQUE(pc_id, os_printer_key)`. Скрытие принтера не удаляет строку. Удалённая очередь помечается `installed=false`.

### 2.5. `print_jobs`

| Поле | Тип | Описание |
|---|---|---|
| `id` | UUID PK | ID задания |
| `user_telegram_id` | BIGINT FK → users | Автор |
| `pc_id` | UUID FK → print_nodes | Назначенный ПК |
| `printer_id` | UUID FK → printers | Исходно выбранный принтер |
| `source_filename` | TEXT | Безопасное исходное имя для отображения |
| `source_mime` | TEXT | MIME исходника |
| `source_size` | BIGINT | Размер исходника |
| `source_sha256` | TEXT | Контрольная сумма исходника |
| `source_storage_key` | TEXT NULL | Ключ оригинала; NULL после очистки |
| `pdf_sha256` | TEXT | Контрольная сумма нормализованного PDF |
| `pdf_storage_key` | TEXT NULL | Ключ PDF; NULL после очистки |
| `page_count` | INTEGER | Число страниц PDF |
| `settings` | JSONB | Последние подтверждённые настройки |
| `settings_schema_version` | INTEGER | Версия схемы настроек |
| `capabilities_hash` | TEXT | Снимок возможностей, по которому выбирались настройки |
| `revision` | BIGINT | Монотонная версия задания |
| `status` | TEXT | Состояние из архитектурного документа |
| `settings_owner` | TEXT | `telegram` или `pc` |
| `pc_received_at` | TIMESTAMPTZ NULL | Время подтверждённого сохранения на ПК |
| `pc_claimed_at` | TIMESTAMPTZ NULL | Время передачи управления ПК |
| `created_at` | TIMESTAMPTZ | Создание |
| `updated_at` | TIMESTAMPTZ | Изменение |
| `expires_at` | TIMESTAMPTZ | Дата окончания срока хранения |
| `expiry_warning_sent_at` | TIMESTAMPTZ NULL | Дата предупреждения за 24 часа |
| `completed_at` | TIMESTAMPTZ NULL | Завершение |
| `deleted_at` | TIMESTAMPTZ NULL | Удаление активных данных |
| `sync_conflict` | BOOLEAN | Обнаружен конфликт офлайн-ревизий, default false |
| `telegram_chat_id` | BIGINT NULL | Личный чат для обновления сообщения |
| `telegram_message_id` | BIGINT NULL | Сообщение карточки задания |

Индексы:

- `(pc_id, status, created_at)` для очереди ПК;
- `(user_telegram_id, created_at DESC)` для истории пользователя;
- `(status, expires_at)` для очистки;
- `(settings_owner, status)` для контроля редактирования.

После успешной печати или удаления файлов `source_storage_key` и `pdf_storage_key` очищаются. Метаданные сохраняются 90 дней.

### 2.6. `print_attempts`

Одна задача может иметь несколько ручных попыток, если предыдущая завершилась ошибкой.

| Поле | Тип | Описание |
|---|---|---|
| `id` | UUID PK | ID попытки |
| `job_id` | UUID FK → print_jobs | Задание |
| `attempt_no` | INTEGER | Номер попытки, уникален внутри задания |
| `pc_id` | UUID FK → print_nodes | ПК выполнения |
| `printer_id` | UUID FK → printers | Фактический принтер этой попытки |
| `settings_snapshot` | JSONB | Неизменяемые настройки именно этой попытки |
| `status` | TEXT | `starting`, `submitted`, `processing`, `completed`, `failed`, `cancelled`, `unknown` |
| `os_job_id` | TEXT NULL | ID задания в системном спулере |
| `started_at` | TIMESTAMPTZ | Запуск |
| `submitted_at` | TIMESTAMPTZ NULL | Передача спулеру |
| `finished_at` | TIMESTAMPTZ NULL | Завершение |
| `error_code` | TEXT NULL | Машинный код ошибки |
| `error_message` | TEXT NULL | Краткая безопасная ошибка |
| `raw_status` | JSONB NULL | Диагностический статус ОС без секретов |

Ограничение: `UNIQUE(job_id, attempt_no)`.

### 2.7. `print_job_events`

Append-only журнал:

- `id BIGSERIAL PRIMARY KEY`;
- `job_id UUID`;
- `event_type TEXT`;
- `actor_type TEXT` (`user`, `admin`, `pc`, `system`);
- `actor_id TEXT NULL`;
- `from_status TEXT NULL`;
- `to_status TEXT NULL`;
- `revision BIGINT`;
- `payload JSONB`;
- `created_at TIMESTAMPTZ`.

В журнал не записывать содержимое файла, токены, пароли и полный текст документа. Настройки можно записывать в безопасном структурированном виде.

### 2.8. `device_enrollment_tokens`

| Поле | Тип | Описание |
|---|---|---|
| `id` | UUID PK | Запись токена |
| `token_hash` | TEXT UNIQUE | Хэш одноразового токена |
| `created_by_admin_id` | BIGINT | Telegram ID администратора |
| `created_at` | TIMESTAMPTZ | Создание |
| `expires_at` | TIMESTAMPTZ | Срок действия, 24 часа |
| `used_at` | TIMESTAMPTZ NULL | Одноразовое использование |
| `used_by_pc_id` | UUID NULL | Зарегистрированный ПК |

Сам одноразовый токен показывается администратору только при генерации и не хранится в открытом виде.

### 2.9. `telegram_outbox`

Надёжная очередь исходящих Telegram-сообщений:

- `id UUID PK`;
- `idempotency_key TEXT UNIQUE`;
- `chat_id BIGINT`;
- `payload JSONB`;
- `status TEXT` (`pending`, `sent`, `failed`);
- `attempts INTEGER`;
- `next_attempt_at TIMESTAMPTZ`;
- `last_error TEXT NULL`;
- `created_at`, `sent_at`.

Позволяет не терять уведомления при перезапуске backend или временной ошибке Telegram API.

### 2.10. `user_printer_preferences`

Последние настройки пользователя для конкретной очереди печати. Используются как начальное предложение при следующем задании, но только если capability hash совпадает.

- `user_telegram_id BIGINT FK → users`;
- `printer_id UUID FK → printers`;
- `capabilities_hash TEXT`;
- `settings JSONB`;
- `updated_at TIMESTAMPTZ`;
- primary key `(user_telegram_id, printer_id)`.

При смене capability hash сохранённые значения повторно валидируются; неподдерживаемые поля заменяются defaults нового snapshot.

### 2.11. `device_outbox_events`

Надёжные серверные события для конкретного ПК:

- `id BIGSERIAL PRIMARY KEY` — cursor;
- `pc_id UUID`;
- `event_type TEXT`;
- `payload JSONB`;
- `created_at TIMESTAMPTZ`;
- `acked_at TIMESTAMPTZ NULL`.

WebSocket сообщает о наличии новых событий; REST sync выдаёт события начиная с последнего cursor. После локального применения ПК подтверждает cursor.

### 2.12. `processed_telegram_updates`

`update_id BIGINT PRIMARY KEY`, `processed_at TIMESTAMPTZ`. Защищает от повторной обработки одного update при повторной доставке long polling.

### 2.13. `telegram_media_groups`

Временная таблица для Telegram albums:

- `media_group_id TEXT PRIMARY KEY`;
- `user_telegram_id BIGINT`;
- `items JSONB` — упорядоченные элементы с Telegram `file_id`, именами и MIME;
- `last_update_at TIMESTAMPTZ`;
- `finalized_at TIMESTAMPTZ NULL`.

Worker завершает сбор после короткого окна тишины (начальное значение 2 секунды), затем создаёт одно задание. Повторно поступившие элементы не добавляются дважды.

## 3. Состояние настроек и формат JSONB

Пример `settings` (ID возможностей — системные стабильные идентификаторы; реальные значения зависят от драйвера):

```json
{
  "copies": 2,
  "pages": { "mode": "all", "ranges": [] },
  "orientation": "auto",
  "duplex": "two-sided-long-edge",
  "color_mode": "monochrome",
  "media_size_id": "iso_a4_210x297mm",
  "scaling": "fit",
  "quality_id": "normal",
  "input_tray_id": null,
  "n_up": 1,
  "page_parity": "all",
  "reverse_order": false,
  "collate": true,
  "vendor_options": {
    "eco_mode": false
  }
}
```

Валидатор обязан проверять каждый ID и значение по `capabilities` конкретного принтера. Неизвестные/устаревшие поля не передавать драйверу.

## 4. Локальная SQLite на ПК

Минимальные таблицы:

### `local_jobs`

Хранит локальную копию задания: `job_id`, `user_display`, `source_filename`, `pc_id`, `printer_id`, `status`, `settings`, `settings_owner`, `revision`, `expires_at`, `pdf_path`, `pdf_sha256`, `received_at`, `updated_at`, `last_server_cursor`.

### `local_printers`

`printer_id`, `os_printer_key`, `system_name`, `display_name`, `published`, `installed`, `capabilities_json`, `capabilities_hash`, `last_seen_at`.

### `local_attempts`

Локальные print attempts с ID, номером, настройками, системным job ID, статусами и временными метками. Для offline claim/outbox хранить `base_revision`; при reconnect сравнивать его с серверной revision. Конфликт не разрешать молчаливым last-write-wins.

### `local_outbox`

Append-only события, возникшие на ПК (claim, settings changed, print started/status/result, delete, expiry). У каждого события UUID и `idempotency_key`; события удаляются только после серверного ACK.

### `local_meta`

`server_time_offset`, `last_sync_cursor`, `last_successful_heartbeat`, `device_id`, `schema_version`.

Все файлы — в системном каталоге приложения:

- Windows: `%ProgramData%/PrintAgent/`;
- Linux: `/var/lib/print-agent/`.

Каталоги недоступны непривилегированным сторонним процессам; доступ GUI идёт через службу и IPC. После завершения печати/удаления локальные файлы документа удаляются, метаданные остаются в пределах срока локальной истории.

## 5. Миграции и очистка

- Только версионированные SQL migrations.
- Миграции запускаются сервером при старте под advisory lock; при невозможности миграции сервер не начинает принимать задания.
- Очистка файлов идемпотентна: сначала задание переводится в конечное состояние и storage keys очищаются транзакционно, затем фоновой задачей удаляются физические файлы. При сбое удаление повторяется.
- История старше 90 дней очищается пакетами.
- Просроченные задания и media group batches очищаются отдельными worker-ами.
