# Промпт агенту-кодеру: Telegram-система печати

Ты — ведущий инженер, которому поручена реализация системы печати по согласованной архитектуре. Перед началом обязательно прочитай полностью:

1. `ARCHITECTURE.md`
2. `DATABASE.md`
3. `API.md`
4. `PRINTING.md`
5. `DEPLOYMENT.md`

Эти документы являются основным источником требований. Не заменяй согласованные решения собственными упрощениями. Если код/технический прототип выявляет невозможность реализации отдельного требования, зафиксируй конкретную причину, затронутые ОС/драйверы и безопасный fallback. Не заявляй о поддержке функции, пока она не подтверждена тестом.

## 1. Цель

Разработать полноценную систему:

- Telegram-бот и Mini App для пользователей;
- Go backend с HTTP API и PostgreSQL;
- серверную конвертацию документов в PDF;
- Go Print Service для Windows и Linux;
- Wails 3 + Vue 3 desktop GUI;
- Windows/CUPS printer adapters;
- надёжную доставку заданий, управление владельцем настроек, офлайн-режим и историю;
- Podman Compose deployment, запускаемый одной командой.

Печатать автоматически запрещено. Физический запуск печати разрешён только по нажатию `Напечатать` в GUI ПК печати.

## 2. Согласованный стек

### Сервер

- Go, актуальная стабильная версия, совместимая с Wails 3 (Go 1.26+ для Wails 3).
- PostgreSQL.
- Vue 3 + TypeScript для Telegram Mini App.
- REST API + WebSocket.
- Telegram Bot API long polling.
- LibreOffice headless для DOC/DOCX/ODT → PDF.
- Файловое хранилище на persistent volume/host directory.
- Без Redis, RabbitMQ и Kubernetes.

### ПК

- Go Print Service как Windows Service/systemd service.
- Wails 3 + Vue 3 + TypeScript для GUI.
- SQLite для локальной очереди и outbox.
- Windows Print Spooler / PrintCapabilities / PrintTicket / DEVMODE API.
- Linux CUPS / IPP.
- Локальный IPC: Windows Named Pipes, Linux Unix Domain Socket. Не открывать локальный TCP-порт.

Vue для desktop оправдан переиспользованием общих компонентов с Mini App: динамической формы настроек, PDF.js preview, типов и валидаторов. Не копировать эти компоненты и не реализовывать две несовместимые модели настроек.

## 3. Сначала — технический spike, не начинай массовую реализацию

Создай короткую ветку/подпроект `spikes/` и проверь критические риски.

### 3.1. Wails 3 matrix

Проверить сборку и запуск простого GUI на:

- Windows 10 и 11;
- Debian целевой версии;
- Ubuntu целевой версии;
- Fedora;
- Arch/CachyOS.

Проверить WebView2 на Windows и GTK/WebKitGTK runtime на Linux. Основная Wails 3 конфигурация использует GTK4 + WebKitGTK 6.0; старые Debian/Ubuntu могут требовать legacy-вариант Wails 3.0.x. Зафиксировать точные версии дистрибутивов, package dependencies и build tags в документации и CI.

### 3.2. Linux printer spike

На тестовом CUPS printer:

- перечислить уже установленные очереди;
- получить capabilities и options;
- применить A4, duplex, copies, color/mono, quality, tray и vendor option, если доступно;
- отправить тестовый PDF;
- получить job ID и terminal status;
- отменить тестовый job.

Не выполнять network discovery и не добавлять принтеры автоматически.

### 3.3. Windows printer spike

На Windows 10 и 11:

- перечислить установленные очереди;
- получить PrintCapabilities или доступные сведения через DeviceCapabilities/DocumentProperties;
- определить доступные стандартные опции и ограничения;
- напечатать тестовый PDF без интерактивного стандартного диалога Windows;
- получить spooler job ID/status;
- протестировать отмену.

Не считать произвольный PDF валидным RAW payload для любого принтера. До реализации основного Windows adapter выбери и протестируй реальный PDF rendering/print pipeline, совместимый с выбранным API и driver settings. Зафиксируй компромиссы качества/памяти.

### 3.4. Проверка конвертации

Проверить LibreOffice headless на DOC, DOCX, ODT: кириллица, таблицы, встроенные изображения, нестандартные шрифты, многостраничные документы, повреждённые файлы и отсутствие макросов/внешних ссылок. Проверить работу при параллельной конвертации с разными временными профилями LibreOffice.

Результат spike — `docs/TECHNICAL_SPIKES.md` с выводами, версиями, тестовыми матрицами и ограничениями. Не спрашивай пользователя о мелких деталях, которые можно безопасно решить в рамках согласованной архитектуры. Если выявлена блокирующая несовместимость с ОС или драйвером, опиши её до массовой реализации и предложи минимальный безопасный вариант.

## 4. Структура репозитория

Используй монорепозиторий:

```text
print-system/
├── server/
│   ├── cmd/server/
│   ├── internal/
│   │   ├── app/
│   │   ├── auth/
│   │   ├── bot/
│   │   ├── config/
│   │   ├── devices/
│   │   ├── jobs/
│   │   ├── printers/
│   │   ├── retention/
│   │   ├── storage/
│   │   ├── telegramoutbox/
│   │   └── transport/httpapi/
│   ├── migrations/
│   └── Dockerfile
├── converter/
│   ├── cmd/
│   ├── internal/
│   └── Dockerfile
├── miniapp/
│   ├── src/
│   └── package.json
├── desktop/
│   ├── service/
│   │   ├── cmd/
│   │   ├── internal/
│   │   └── platform/
│   │       ├── windows/
│   │       └── linux/
│   └── app/
│       ├── main.go
│       └── frontend/
├── shared/
│   ├── contracts/
│   ├── print-settings-ui/
│   ├── pdf-preview/
│   └── validation/
├── deploy/
│   ├── compose.yaml
│   ├── Caddyfile
│   ├── config/
│   └── .env.example
├── docs/
├── scripts/
├── tests/
└── README.md
```

Можно адаптировать дерево при наличии технического обоснования, но сервер, конвертер, Mini App, PC service и desktop UI должны оставаться логически разделёнными.

## 5. Архитектурные обязательства

### 5.1. Сервер

- Modular monolith, не создавать отдельный микросервис на каждую сущность.
- Bot update handlers вызывают application services; бизнес-логика не должна находиться в обработчиках Telegram.
- Один слой доменных операций используется Telegram bot, HTTP API и workers.
- PostgreSQL repository и явные транзакции для state transitions, settings claim и revision check.
- Outbox для Telegram уведомлений и серверных событий ПК.
- Обработка Telegram updates идемпотентна по `update_id`.
- Миграции БД версионированы; автоматическое применение при старте под advisory lock.
- Не хранить документы в БД.

### 5.2. Telegram

- Только private chats.
- Идентификация по numeric Telegram ID.
- Admin IDs в серверном YAML config; все равноправны.
- Авторизация: `pending/approved/blocked`.
- Отключение проверки авторизации автоматически одобряет всех pending; blocked не разблокируются.
- При блокировке уже созданные jobs остаются в очереди.
- Кнопка открытия Mini App отправляется ботом; не имитировать невозможное автоматическое открытие Mini App.
- Проверять `initData` на сервере; не доверять `initDataUnsafe`.
- Стандартный Bot API, лимит входного документа — 20 МБ. Внешний Bot API endpoint настраивается, но не запускается в стандартном Compose.

### 5.3. Обработка документов

- Допустимые форматы: PDF, DOC, DOCX, ODT, JPEG/JPG, PNG, WebP, TIFF, plain text message.
- PDF с паролем отклонять.
- DOC/DOCX/ODT → PDF через LibreOffice headless.
- Изображения → один PDF; каждое изображение в Telegram media group — отдельная страница в том же задании.
- Одиночные сообщения/файлы — отдельные задания.
- Текст — обычный текст, без Markdown.
- Для PDF.js использовать тот же normalised PDF, который затем передаётся на печать.
- Проверять фактический тип файла, не доверять только расширению.
- Санитизировать имена, не допускать path traversal.

### 5.4. Принтеры

- Получать только системно установленные очереди.
- Не выполнять network discovery, не устанавливать драйверы и не менять сетевые настройки.
- Новый принтер по умолчанию unpublished.
- Пользовательские имена принтеров задаются только локально.
- Новый/изменённый capability snapshot имеет hash и версию.
- Не показывать unsupported options и не подменять драйверные значения догадками.
- Все динамические поля валидировать на ПК непосредственно перед печатью.

### 5.5. Владелец настроек

- Отделить job status от settings owner (`telegram` или `pc`).
- Получение файла ПК не передаёт ownership.
- Вход в editor на ПК атомарно claim-ит задание.
- После claim Telegram не может менять настройки; закрытие editor не возвращает ownership.
- Claim и edit защищены `revision` и idempotency key.
- Одновременные изменения завершаются контролируемым конфликтом, не last-write-wins.
- Использовать connection lease: heartbeat 15 секунд, lease 45 секунд. После пропажи связи Telegram временно блокирует изменение уже полученных ПК заданий; локальный ПК может claim/edit/print после истечения lease.
- Offline events хранятся в SQLite outbox и синхронизируются при reconnect. Offline claim содержит `base_revision`; если серверная revision успела измениться до истечения lease, не делать last-write-wins: выставить `sync_conflict`, сохранить оба snapshots и потребовать сверки на ПК. Фактический settings snapshot каждой print attempt сохранять всегда.

### 5.6. Печать

- Print Service — единственный владелец системного доступа к принтерам.
- GUI передаёт команды через Named Pipe/Unix socket.
- Кнопка `Напечатать` есть только в GUI.
- Задание не отправляется спулеру автоматически при получении.
- Создавать immutable print attempt с snapshot настроек перед каждой попыткой.
- Ошибка не вызывает автоматический retry; оператор может исправить настройки и вручную начать новую попытку.
- Успех означает завершение/обработку системной очередью, а не физически доказанный выход бумаги.
- При смене принтера автоматически валидировать значения; несовместимые опции сбросить на defaults нового принтера и дать оператору их изменить.
- Нельзя тихо переключать принтер.

### 5.7. Локальная очередь и offline

- SQLite содержит задания, локальные пути, revisions, settings owner, attempts, cursor и outbox.
- Скачанный файл пишется атомарно и проверяется SHA-256; ACK серверу только после локальной фиксации.
- Служба остаётся работающей при закрытии GUI.
- Очередь общая для всех локальных пользователей ОС.
- GUI автоматически открывается/выводится на передний план при новом задании, если есть активный пользовательский сеанс. Если никто не вошёл — задание сохраняется до входа.
- Offline print доступен только для ранее полученных и локально сохранённых заданий после истечения lease.
- Проверять локальный expires_at; просроченные документы нельзя печатать.
- Все события во время офлайна добавлять в durable outbox. Sync должен поддерживать повторы, ACK и конфликтные события.

## 6. Обязательные функции GUI ПК

Вкладки:

1. **Очередь** — старые задания сверху; пользователь, имя файла, дата, принтер, число страниц/копий и основные параметры; preview.
2. **Напечатанные** — краткая история последних локальных заданий.
3. **Принтеры** — установленные системные принтеры, публикация, состояние и отображаемое имя.

Дополнительно:

- при поступлении задания GUI автоматически открывается/активируется, но не создаёт несколько окон для нескольких jobs;
- открытие editor запускает claim;
- смена принтера доступна только на любой опубликованный принтер того же ПК;
- удаление до печати доступно локально;
- «Напечатать» доступна только на ПК;
- печать недоступного принтера не запускается; job остаётся в очереди и показывает причину;
- выделение и удаление нескольких заданий одновременно не требуется.

## 7. Параметры печати и UI

Сделать единый тип `PrintSettings` и `PrinterCapabilities`, использовать их в Mini App и Wails UI. Defaults драйвера — основа; последние настройки пользователя для конкретного принтера можно предлагать как prefill только при совпадающем capability hash и после повторной валидации.

Обязательные общие поля:

- copies;
- pages (all/ranges);
- duplex;
- media size;
- orientation;
- color mode;
- scaling;
- quality;
- input tray;
- N-up 1/2/4/6/9, если драйвер поддерживает;
- page parity all/odd/even;
- reverse order;
- collate;
- vendor options.

Редкие и драйверные значения отображать в «Дополнительно». Буклет не реализовывать самостоятельно; показать только если опция доступна от драйвера.

PDF.js preview должен показывать нормализованный PDF. Считать листы с учётом duplex/N-up только если вычисление достоверно; отдельно показывать количество страниц документа и предполагаемое количество физических листов.

## 8. Сроки и очистка

- Ненапечатанное задание истекает через 7 дней.
- За 24 часа отправить одно предупреждение.
- Просмотр/редактирование срок не продлевает.
- На `completed` файлы удаляются с сервера и ПК, история хранится 90 дней.
- На expiry удалить файлы сервера и локальные копии при reconnect; локальная служба должна сама соблюдать expires_at во время офлайна.
- При print failure файл оставить и сохранить возможность ручной повторной попытки.
- Администратор при блокировке пользователя не удаляет автоматически его ожидающие задания.

## 9. Административные функции Telegram

- Показать/найти пользователей; посмотреть status; approve/block/unblock.
- Включить/выключить авторизацию.
- При выключении перевести pending в approved.
- Показать список ПК, online/offline, last seen, принтеры.
- Генерировать одноразовый registration token (24 часа, одно применение).
- Отзывать PC credential.
- Переименовывать ПК.
- Не переименовывать принтеры через Telegram.
- Просматривать все задания, задания пользователя и ошибки.
- Удалять задания, которые ещё не получены ПК; после получения удаление выполняется на ПК.
- Статистика по количеству заданий, страниц и копий.

## 10. Podman Compose

Серверный комплекс должен запускаться одной командой:

```bash
podman-compose up -d
```

В стандартном Compose:

- `server`;
- `db` (PostgreSQL);
- `converter`;
- `caddy` (или документированный внешний reverse proxy mode);
- persistent volumes для PostgreSQL и файлов.

Стандартный Telegram Bot API остаётся внешним. `api_base_url` и `file_base_url` настраиваются так, чтобы Bot API Server мог быть размещён на другой машине. Не добавлять локальный Bot API Server в Compose по умолчанию.

Добавить `.env.example`, конфигурацию YAML, healthchecks, автоматические migrations, restart policies, отсутствие публичного DB/converter ports. Не терять volumes при обычном `down`.

## 11. План реализации по этапам

### Этап 0. Spike и техническая фиксация

Выполнить раздел 3 этого промпта. Сохранить результат в `docs/TECHNICAL_SPIKES.md`. Не начинать реализацию Windows печати до работающего PDF-print POC.

### Этап 1. Контракты и модель

- Создать Go modules/packages.
- Зафиксировать `PrintSettings`, `PrinterCapabilities`, `Job`, `PrintAttempt`, `DeviceEvent` в shared/contracts.
- Создать миграции PostgreSQL и SQLite.
- Добавить state machine и unit tests.
- Описать OpenAPI и WebSocket event schema.

### Этап 2. Серверная основа

- Конфигурация и secrets.
- PostgreSQL repositories.
- Telegram update processing и idempotency.
- User approval/admin callbacks.
- Device enrollment tokens.
- Outboxes и workers.
- REST middleware/auth, health checks.

### Этап 3. Конвертер и файловый lifecycle

- Upload/download pipeline с лимитом 20 МБ.
- MIME sniffing и safe filenames.
- PDF validation/password rejection.
- LibreOffice DOC/DOCX/ODT conversion.
- Image to PDF (JPEG, PNG, WebP, TIFF), orientation handling.
- Plain text to PDF.
- File checksums, atomic writes, cleanup and expiry.
- Tests with Cyrillic and multipage samples.

### Этап 4. Mini App

- Vue 3 + TypeScript.
- Telegram initData auth.
- Document preview PDF.js.
- Published printer selection with PC display name and offline status.
- Settings form and dynamic advanced options.
- Revision-safe save/confirm.
- `Изменить` button flow.
- Disable edit after server reports PC ownership/offline uncertainty.

### Этап 5. PC service core

- Windows service/systemd wrappers.
- Device enrollment and credential storage.
- REST sync, WebSocket notifications, reconnect/backoff.
- Local SQLite and file store.
- Local event outbox and cursor ACK.
- Printer enumeration/sync.
- Local IPC.
- Tests for reboot, network loss and partial download.

### Этап 6. Linux printing adapter

- CUPS queue enumeration.
- IPP/CUPS capabilities and vendor options.
- Settings validation.
- PDF submission, status polling and cancel.
- Test matrix using a physical and/or known test CUPS printer.

### Этап 7. Windows printing adapter

- Windows queue enumeration.
- PrintCapabilities/PrintTicket and DEVMODE mapping.
- Validated PDF rendering/print pipeline.
- Spooler job submission/status/cancel.
- Tests on Windows 10 and 11 with at least two driver classes (IPP/class driver and legacy/vendor driver if available).

### Этап 8. Desktop GUI

- Wails 3 and Vue 3.
- Reuse shared `PrintSettingsForm`, `PrinterCapabilities` renderer and PDF preview.
- Queue/history/printers tabs.
- Automatic activation on job arrival and autostart at user login.
- Settings claim and local edit.
- Print action only in GUI.

### Этап 9. Offline conflict handling

- Heartbeat 15 seconds / lease 45 seconds.
- Freeze Telegram edits for downloaded jobs while device lease is expired/uncertain.
- Allow local edit/print after lease expiry.
- Sync local outbox and resolve idempotently.
- Tests for network cut before/after claim, claim/edit simultaneously, print completion offline and reconnect.

### Этап 10. Deployment and release

- Podman Compose and Caddy/external proxy configuration.
- One-command stack startup.
- Windows installer, `.deb`, `.rpm`, PKGBUILD.
- systemd/Windows service install and uninstall.
- configuration validation, logs, backup instructions.
- CI for Go tests, frontend build, migrations and OS-specific compile/build checks.

## 12. Тестирование

Минимальные unit tests:

- state machine allowed/forbidden transitions;
- user authorization transitions;
- Mini App initData validation;
- settings validation against capabilities;
- page range parsing;
- file type/size checks;
- expiry logic;
- idempotency and revision conflicts;
- printer switch resets unsupported settings;
- device lease calculations.

Integration tests:

- Telegram update duplicate delivery;
- approval and block flow;
- document conversion and preview;
- job delivery while PC offline/online;
- interrupted download and resume/retry;
- duplicate ACK and duplicate offline event batch;
- simultaneous Mini App edit and PC claim;
- server restart with pending outboxes;
- local SQLite recovery after service restart;
- expiry while offline;
- print failure and manual retry;
- successful spooler completion and file cleanup.

End-to-end acceptance:

1. Pending user is not allowed to submit a print job until approved.
2. Approved user uploads a PDF under 20 MB and sees a Mini App button.
3. Mini App validates Telegram identity and shows published printers, including offline PC printer records.
4. User configures and confirms; bot message with `Изменить` appears.
5. PC receives and saves the document but does not print it automatically.
6. User can still edit settings in Telegram until PC editor opens/claims.
7. Opening editor on PC makes Telegram settings immutable.
8. Operator can change printer within the same PC and adjust reset fields.
9. Only the PC GUI can start a print attempt.
10. Print status and error are reflected in Telegram.
11. No automatic retry occurs.
12. A job received before server outage can be printed offline after the lease expires; result syncs after reconnect.
13. A job not yet received by PC remains on server until PC reconnects or job expires.
14. Seven-day expiry warning is sent 24 hours before expiry; expiry removes active files.
15. On completion, file payloads are deleted while metadata remains in history.
16. One media group of images produces one multipage job; separate photo messages produce separate jobs.
17. Admin can issue one-time registration token in Telegram and revoke a PC.
18. `podman-compose up -d` starts the server stack from configured deployment directory.

## 13. Качество реализации

- Чётко разделяй transport, application, domain и infrastructure layers.
- Не помещай бизнес-логику в Telegram handlers, HTTP handlers или Vue components.
- Не используй shell concatenation для запуска системных команд.
- Не логируй секреты или содержимое документов.
- Не скрывай ошибки драйвера и не показывай ложный статус «Напечатано», если известен только факт передачи спулеру.
- Не используй in-memory queue как единственное хранилище задания или события.
- Не делай best-effort без сохранения результата/ошибки в БД.
- Не реализуй неоговорённые функции: web admin panel, автообновление, сетевой discovery, auto-print, automatic retry, user quotas.
- После каждого этапа запускай тесты, обновляй README и фиксируй фактические команды сборки.
- При изменении любого API/type/schema обновляй shared contracts, API docs и тесты.
- Держи все платформенно-зависимые вызовы за интерфейсами адаптеров.

## 14. Definition of Done

Проект считается готовым для первой рабочей установки, когда:

- полный пользовательский путь работает от Telegram upload до локального Print Spooler;
- Windows и Linux adapters прошли реальную проверку на целевых ОС;
- Telegram/PC ownership и lease не допускают тихой потери изменений;
- офлайн-очередь переживает reboot и reconnect;
- документы защищены и удаляются согласно retention;
- администраторы могут управлять users/PCs через Telegram;
- файлы и задания не теряются при перезапуске контейнеров/служб;
- серверный комплекс запускается одной командой Podman Compose;
- есть тесты, инструкции установки/backup/restore и актуальная документация технических ограничений.
