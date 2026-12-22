# Технические spike-проверки и ограничения

Дата проверки: 2026-12-21. Окружение: Linux x86_64 (CachyOS/Arch), rootless Podman.

## 1. Версии инструментов

| Компонент | Версия |
|---|---|
| Go | 1.27.4 (в `go.mod` модулей указано `go 1.26.0`) |
| Wails CLI | v3.0.0 (`/tmp/bin/wails3`) |
| Node / npm | 26.15.0 / 12.2.3 |
| GTK | 4.24.2 |
| WebKitGTK 6.0 | 2.54.4 |
| LibreOffice | 26.8.3.1 (на хосте; в контейнере — пакеты Debian 12) |
| CUPS / IPP клиент | системный CUPS, `github.com/OpenPrinting/goipp v1.2.0` |
| Podman / podman-compose | 6.2.1 / 1.6.0 |
| PDF-библиотеки | `pdfcpu v0.16.4`, `go-pdf/fpdf v0.9.0` |
| Wails runtime | `@wailsio/runtime` из workspace |

## 2. Wails 3 matrix

### Проверено

- Arch/CachyOS (текущий хост), GTK 4 + WebKitGTK 6.0.
- Собран `desktop/app/bin/print54-desktop` (Go + встроенный `frontend/dist`).
- Runtime smoke на дисплее `:1`: окно открывается, ассеты загружаются, вызовы
  backend через сгенерированные Wails bindings работают, ошибок привязки нет.
- Smoke выполнен с локальным `printservice` и временными
  `PRINT54_DATA_DIR` / `PRINT54_SOCKET`.
- Использованы **сгенерированные** bindings
  (`desktop/app/frontend/bindings/printsystem/desktop/service/app/printuiservice.ts`,
  `Call.ByID`). Попытка вызывать `Call.ByName(...)` дала в рантайме
  `unknown bound method name`; этот путь не используется.
- Проверена компиляция desktop service под Windows (`GOOS=windows go build ./...`):
  см. раздел 8.

### Не проверено (обязательно проверить до production)

- Windows 10/11: сборка и запуск Wails, WebView2 Runtime.
- Debian целевой версии, Ubuntu (в т.ч. необходимость legacy build tag
  Wails 3.0.x для старых GTK/WebKit), Fedora.
- Автозапуск GUI при входе в сеанс и установщики `.exe`/`.deb`/`.rpm`/PKGBUILD:
  скрипты и шаблоны добавлены (`scripts/build-packages.sh`,
  `scripts/build-windows.ps1`, `packaging/`), Linux-пакеты собраны на CachyOS;
  установка на чистых Debian/Ubuntu/Fedora и NSIS-установщик на Windows не
  проверялись.
- Матрица должна быть продублирована в CI на конкретных релизах дистрибутивов.

## 3. Linux printer spike (CUPS/IPP)

Реализовано в `desktop/service/internal/adapter/cups.go`:

- перечисление установленных CUPS-очередей через IPP over Unix socket
  `/run/cups/cups.sock` (`goipp`);
- состояние очереди/принтера, отправка и отмена задания через IPP/lp;
- vendor options читаются через `lpoptions -p NAME -l` (без shell, с `LC_ALL=C`),
  стандартные возможности и media sizes — из IPP-атрибутов очереди;
- PPD-only варианты `PageSize`, которые CUPS не отдаёт в IPP `media-supported`
  (например, `BrA4_B` = «A4 (borderless)» у Brother), добавляются в
  `media_sizes` из `lpoptions` и передаются в `lp` как `-o PageSize=<id>`;
  стандартные IPP media по-прежнему передаются как `-o media=<id>`;
- `lp -d NAME -o ...` запускается через `exec.CommandContext` с массивом
  аргументов; из вывода извлекается spooler job ID;
- `preparePDF` применяет диапазоны страниц, чётность и обратный порядок через
  `pdfcpu`; N-up только если очередь реально объявляет `number-up`;
- network discovery отсутствует, принтеры не создаются автоматически.

Проверено на локальной очереди `DCP-T510W` (dnssd/IPP):

- `TestCUPSLocalQueries` (read-only): очередь найдена, состояние `ready`,
  capabilities собраны и запечатаны hash, defaults проходят
  `contracts.ValidateSettings`; в логе теста — 38 media sizes (включая
  PPD-вариант `BrA4_B` «A4 (borderless)») и 18 vendor options.
- `TestParseLPOptions` — парсер вывода `lpoptions` с кириллицей и значениями
  в кавычках.

Не проверено:

- Фактическая физическая печать PDF, перевод задания в `completed` спулером и
  отмена на реальном принтере в рамках автоматического прогона **не
  выполнялись** (чтобы не отправлять незапрошенные страницы на принтер).
  Submission/cancel/polling покрыты кодом и unit/integration-тестами с fake
  adapter, но не физическим листом бумаги.
- Другие модели принтеров и драйверы (в т.ч. vendor options разных классов).

## 4. Windows printer spike

**Частично проверено на Windows 11 (10.0.22631); печать и отмена не проверены.**
`desktop/service/internal/adapter/windows.go` реализован под build tag
`windows`:

- перечисление очередей — `winspool.drv` `EnumPrintersW`;
- capabilities читаются через `DocumentPropertiesW` (DEVMODE) и
  `DeviceCapabilitiesW`: media sizes, duplex, color, orientation, quality,
  input trays, max copies; снимок запечатывается capability hash;
- ошибка чтения возможностей не публикует очередь для Telegram и не даёт
  печатать из Mini App: снимок очищается, локально сохраняется `last_error`,
  публикация запрещена до успешного повторного чтения;
- отправка PDF, spooler job ID, terminal status и отмена возвращают явную
  ошибку «не реализовано/не проверено», а не ложный успех.

Проверено на локальном хосте Windows 11:

- `TestPrinterInfo2Layout` — регрессионный тест раскладки `PRINTER_INFO_2W`
  (краш службы при декодировании `EnumPrintersW`);
- ручной read-only тест `TestWindowsLiveCapabilities`
  (`PRINT54_WINDOWS_LIVE_TEST=1`, по умолчанию пропускается): `GetCapabilities`
  успешно прочитал все четыре локальные очереди (OneNote, Microsoft Print to
  PDF, оба Brother DCP-T510W).

До production необходимо:

1. Выбрать и проверить реальный PDF-rendering/print pipeline (нельзя считать
   произвольный PDF валидным RAW для любого драйвера; компромиссы памяти и
   качества зафиксировать).
2. Реализовать маппинг `PrintSettings` → `PrintTicket`/`DEVMODE`, включая
   vendor options.
3. Проверить отправку, spooler job ID, terminal status и отмену на Windows 10/11
   минимум с двумя классами драйверов.
4. Проверить установку как Windows Service, `%ProgramData%/PrintAgent/` ACL,
   WebView2 и установщик.

## 5. Конвертация

Реализовано в `converter/` (HTTP `POST /v1/normalize`, `GET /healthz`):

- определение типа по байтам до запуска LibreOffice;
- LibreOffice headless с уникальным
  `-env:UserInstallation=file:///tmp/...`, макросы отключены, отдельные
  временные outdir/home, kill process group по таймауту;
- изображения (JPEG/PNG/WebP/TIFF) → одна страница A4 на изображение с учётом
  EXIF-ориентации;
- текст (UTF-8) → A4, поля 10 мм, встроенный DejaVu Sans 11pt;
- PDF проверяется `pdfcpu`; зашифрованные PDF отклоняются
  (`PDF_PASSWORD_PROTECTED`), повреждённые — `CONVERSION_FAILED`.

Проверено:

- `go test ./...` в `converter` (кириллица в DOC/DOCX/ODT, таблицы и
  изображения в samples, параллельные конвертации с разными профилями,
  EXIF-ориентация, отклонение password/corrupt PDF).
- Spike-конвертация `spikes/conversion/samples/{doc,docx,odt}` на хосте:
  код возврата 0, ~2.1–2.2 c на документ.
- Конвертация внутри compose-контейнера проверена отдельно (см. раздел 7).

Ограничения: качество сложной вёрстки зависит от шрифтов, установленных в
контейнере (добавлены `fonts-dejavu-core`, `fonts-liberation`); лимит входного
документа 20 МБ; макросы и внешние ссылки не исполняются политикой профиля
LibreOffice, но полная гарантия безопасности сложных офисных файлов требует
дополнительного sandbox-аудита.

## 6. Офлайн lease, конфликты и идемпотентность

Проверено интеграционными тестами:

- server (`server/internal/integration/*_test.go`): end-to-end поток,
  офлайн-конфликт claim и settings с сохранением обоих снимков в журнале и
  `claim_result`, без передачи владельца; duplicate event batch
  (`duplicate_accepted` / `duplicate_conflict`); заморозка редактирования в
  Telegram при истёкшем/неизвестном lease; предупреждение за 24 часа, истечение,
  удаление файлов, retention 90 дней; ручной retry после failed attempt;
  идемпотентность попыток; отсутствие авто-retry;
- desktop service (`desktop/service/internal/queue/engine_test.go`): enroll,
  sync, атомарная загрузка + SHA-256, отказ от commit повреждённого файла,
  офлайн claim/settings/print, конфликт и сверка, completed только после
  обработки спулером, failed требует ручного retry, локальное истечение срока;
- IPC (`desktop/service/internal/ipc/server_test.go`): status, printers,
  publish/rename, events.poll, enroll, отсутствие утечки credential в DTO.

## 7. Podman Compose / развёртывание

Проверено на текущем хосте (rootless Podman 6.2.1, podman-compose 1.6.0):

- `podman-compose up -d --build` из `deploy/` собирает образы `server`
  (multi-stage: Node build Mini App + Go server с embedded migrations) и
  `converter` (Go + LibreOffice headless), поднимает `db` (PostgreSQL 16) и
  `caddy`; порты 80/443 Caddy переопределены через `CADDY_HTTP_PORT` /
  `CADDY_HTTPS_PORT` на 18080/18443, т.к. rootless Podman не может занять <1024.
- Healthchecks: `db` healthy (`pg_isready`), `converter` healthy (`/healthz`),
  `server` healthy (`/readyz` → database/storage ok). Миграции применились
  автоматически (1 запись в `schema_migrations`, 16 таблиц).
- Через Caddy проверены: `/healthz`, `/readyz`, `/miniapp/` и JS/CSS ассеты
  (200), `GET /api/v1/miniapp/printers` без токена (401), `POST
  /api/v1/device/enroll`, heartbeat и `GET /api/v1/device/sync` с реальной БД.
- В контейнере converter проверены реальные конвертации: текст с кириллицей →
  PDF 1.x и `sample.docx` → 3-страничный PDF с SHA-256 в заголовке.
- `podman-compose down` без `-v` сохраняет named volumes (`print54_pgdata`,
  `print54_files`, `print54_caddy_data`, `print54_caddy_config`); после
  повторного `up -d` зарегистрированный ПК и данные БД на месте. `down -v`
  удаляет volumes.

Ограничения:

- Проверка выполнена в rootless Podman; на обычном хосте с разрешёнными 80/443
  используются значения по умолчанию (`CADDY_HTTP_PORT=80`,
  `CADDY_HTTPS_PORT=443`).
- Реальный TLS-сертификат Let's Encrypt и реальный публичный домен не
  проверялись; Caddyfile для production использует `{$PUBLIC_DOMAIN}` и
  `{$ACME_EMAIL}`. При пустом `ACME_EMAIL` в compose подставляется
  `admin@example.org`, чтобы Caddyfile был валиден.
- Windows/macOS хосты не проверялись.
- В smoke `TELEGRAM_BOT_TOKEN` был пуст (бот отключён); реальный Telegram не
  проверялся (см. раздел 8).

## 8. Telegram и внешние зависимости

- Реальный Telegram Bot API с боевым токеном не проверялся: все сценарии
  бота и Mini App проверены через fake Telegram Bot API (`httptest`) и
  подписанный `initData` в тестах сервера.
- `api_base_url` и `file_base_url` конфигурируемы; локальный Bot API Server в
  Compose не входит.
- Mini App в реальном Telegram WebView не открывался (проверены сборка,
  typecheck и работа с API в браузерном/тестовом окружении).

## 9. Компиляция под Windows

- `GOOS=windows GOARCH=amd64 go build ./...` в `desktop/service` и
  `desktop/app` проходит после исправления scaffold `windows.go` и добавления
  `github.com/Microsoft/go-winio v0.6.2` (Named Pipe IPC).
- Это фиксирует только отсутствие ошибок компиляции и **не** заменяет
  runtime-тест Windows. Windows GUI (Wails/WebView2), служба, драйверы и
  печать не запускались.
