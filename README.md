# Print54 — система печати документов через Telegram

MVP-реализация по спецификациям в корне репозитория. Пользователь отправляет
документ боту в Telegram, настраивает печать в Mini App, а оператор на ПК
запускает печать вручную в desktop GUI. Автоматическая печать и автоматический
retry отсутствуют.

## Состав репозитория

| Путь | Что это |
|---|---|
| `shared/contracts` | Go-модуль `printsystem/contracts`: `PrintSettings`, `PrinterCapabilities`, `Job`, `PrintAttempt`, события, state machine, валидация, defaults/reset, расчёт hash |
| `shared/ui` | Vue 3 + TS пакет `@print54/ui`: общие `PrintSettingsForm`, `PdfPreview`, хелперы валидации/сброса/оценки листов |
| `server` | Go modular monolith: PostgreSQL + миграции, Telegram bot (long polling), Mini App API, Device API, WebSocket, outbox уведомлений, workers истечения/очистки |
| `converter` | Go-сервис нормализации в PDF: LibreOffice headless (DOC/DOCX/ODT), изображения с EXIF, текст с встроенным DejaVu Sans, проверка PDF |
| `miniapp` | Telegram Mini App (Vue 3 + TypeScript + Vite), использует `@print54/ui` |
| `desktop/service` | Print Service: локальная очередь SQLite, файловое хранилище, outbox, sync/WebSocket, lease, офлайн-конфликты, IPC (Unix socket / Named Pipe), CUPS адаптер |
| `desktop/app` | Wails 3 + Vue 3 desktop GUI: вкладки «Очередь», «Напечатанные», «Принтеры»; использует `@print54/ui` |
| `deploy` | Podman Compose (`compose.yaml`), `Caddyfile`, `config/server.yaml`, `.env.example` |
| `docs` | OpenAPI (`docs/openapi.yaml`), схема WebSocket/событий (`docs/WEBSOCKET.md`), технические spike-ограничения (`docs/TECHNICAL_SPIKES.md`) |
| `spikes` | Материалы ранних spike-проверок (Wails, конвертация, тестовые файлы принтера) |

Проектные спецификации: [ARCHITECTURE.md](ARCHITECTURE.md),
[DATABASE.md](DATABASE.md), [API.md](API.md), [PRINTING.md](PRINTING.md),
[DEPLOYMENT.md](DEPLOYMENT.md), [AGENT_PROMPT.md](AGENT_PROMPT.md).

## Быстрый запуск серверного стека (Podman Compose)

```bash
cd deploy
cp .env.example .env
# отредактировать deploy/.env: TELEGRAM_BOT_TOKEN, POSTGRES_PASSWORD,
# DATABASE_URL (тот же пароль), SESSION_SECRET, PUBLIC_DOMAIN, PUBLIC_BASE_URL,
# ACME_EMAIL, ALLOW_PLAIN_HTTP
# в deploy/config/server.yaml указать telegram.admin_ids (числовые Telegram ID)
podman-compose up -d --build
```

Сервисы:

- `db` — PostgreSQL 16, без публичного порта, named volume `pgdata`;
- `converter` — LibreOffice headless, без публичного порта, healthcheck `/healthz`;
- `server` — миграции под advisory lock при старте, healthcheck `/readyz`, без публичного порта; Mini App собирается внутри образа и раздаётся по `/miniapp/`;
- `caddy` — единственный публичный вход (80/443, TLS для домена), проксирует REST, WebSocket и Mini App на `server:8080`.

Volumes `pgdata`, `files`, `caddy_data`, `caddy_config` сохраняются при
`podman-compose down` и удаляются только `podman-compose down -v`.

Локальный smoke без TLS и на rootless Podman (если нельзя занять порты <1024):
в `deploy/.env` задать `PUBLIC_DOMAIN=:80`, `PUBLIC_BASE_URL=http://localhost:18080`,
`ALLOW_PLAIN_HTTP=true`, `CADDY_HTTP_PORT=18080`, `CADDY_HTTPS_PORT=18443`.

### Проверка развёртывания (фактически выполнена)

На текущем хосте (rootless Podman 6.2.1, podman-compose 1.6.0):

1. `podman-compose up -d --build` — образы `print54_server` и
   `print54_converter` собраны, все healthchecks зелёные, миграции применены
   (16 таблиц).
2. Через Caddy: `/healthz`, `/readyz`, `/miniapp/` и ассеты (200),
   `GET /api/v1/miniapp/printers` без токена (401), `POST /api/v1/device/enroll`,
   heartbeat и `GET /api/v1/device/sync` с реальной БД.
3. В контейнере `converter` проверены текст с кириллицей и `sample.docx` →
   PDF (3 страницы, SHA-256 в заголовке).
4. `podman-compose down` без `-v` → `up -d` сохранил зарегистрированный ПК и
   данные БД; затем `down -v` удалил тестовый стенд.

Подробности и ограничения: [docs/TECHNICAL_SPIKES.md](docs/TECHNICAL_SPIKES.md).

## Администрирование через Telegram

Команды бота для ID из `telegram.admin_ids`: `/admin` (меню), `/pending`,
`/users [id|имя|username]`, `/pcs`, `/token` (одноразовый токен регистрации ПК
на 24 часа), `/jobs`, `/stats`, `/auth`. Одобрение/блокировка пользователей и
отзыв/переименование ПК доступны через inline-кнопки.

## Установка ПК печати

ПК печати настраивается отдельно от серверного Compose.

```bash
# 1. Собрать Print Service
cd desktop/service
go build -o bin/printservice ./cmd/printservice

# 2. Получить в боте одноразовый токен (/token) и зарегистрировать ПК
./bin/printservice enroll --server https://print.example.org --token <TOKEN> --name "Кабинет 101"

# 3. Запустить службу (локальный IPC, без TCP-портов)
./bin/printservice run
# статус через IPC:
./bin/printservice status
```

Данные и конфигурация по умолчанию: `~/.local/share/print54/` (или
`$XDG_DATA_HOME/print54`, переопределяется `PRINT54_DATA_DIR`), IPC сокет —
`/run/print54/printservice.sock`, иначе `$XDG_RUNTIME_DIR/print54/printservice.sock`
(переопределяется `PRINT54_SOCKET`). Credential хранится в `agent.json` с
правами `0600` и не передаётся в GUI.

Desktop GUI (Wails 3):

```bash
# Сборка frontend и приложения
npm install
npm run build:desktop-ui
cd desktop/app
/tmp/bin/wails3 generate bindings -ts -clean=true   # при изменении методов PrintUIService
go build -o bin/print54-desktop .
./bin/print54-desktop
```

Перед запуском GUI должен работать локальный `printservice` с тем же
`PRINT54_SOCKET`. Принтеры видны в GUI после локального refresh; по умолчанию
они не опубликованы, публикация и локальное переименование выполняются только
в GUI. Принтеры не ищутся по сети и не создаются автоматически. Печать
запускается только кнопкой «Напечатать»; при ошибке требуется ручной повтор.

## Команды сборки и тестов

Проверенные команды:

```bash
# Go contracts
cd shared/contracts && go test ./...

# Converter (юнит + реальные конвертации LibreOffice, если soffice установлен)
cd converter && go test ./...

# Server: обычные тесты и интеграционные с PostgreSQL
cd server && go test ./...
TEST_DATABASE_URL='postgres://printapp:testpass@127.0.0.1:55432/printapp_test?sslmode=disable' \
  go test ./internal/integration/ -v

# Desktop service (CUPS read-only тест пропускается, если нет локального CUPS)
cd desktop/service && go test ./...
# Проверка компиляции под Windows (runtime не проверялся)
GOOS=windows GOARCH=amd64 go build ./...

# Desktop GUI backend
cd desktop/app && go build ./...

# Frontend workspaces
npm install
npm run typecheck -w @print54/miniapp
npm run typecheck -w @print54/desktop-ui
npm run build:miniapp
npm run build:desktop-ui
```

Интеграционные тесты сервера пропускаются, если `TEST_DATABASE_URL` не задан.
Они покрывают полный поток (enroll, auth, принтеры, задания, preview, confirm,
Telegram card, sync, WebSocket, идемпотентность, claim/owner, lease freeze,
офлайн-конфликты с сохранением обоих снимков, истечение/предупреждение/retention,
ручной retry, удаление файлов).

## Документация API

- [docs/openapi.yaml](docs/openapi.yaml) — OpenAPI 3.1 REST API (Mini App и Device API).
- [docs/WEBSOCKET.md](docs/WEBSOCKET.md) — WebSocket handshake, сообщения и формат событий/батчей.
- [API.md](API.md), [DATABASE.md](DATABASE.md), [PRINTING.md](PRINTING.md), [ARCHITECTURE.md](ARCHITECTURE.md) — исходные спецификации.

## Резервное копирование

```bash
# PostgreSQL из compose-стека (пример)
podman exec print54_db_1 pg_dump -U printapp printapp > backups/printapp-$(date +%F).sql
# Файловый volume print54_files (согласованное окно с БД)
podman volume export print54_files -o backups/files-$(date +%F).tar
```

Восстановление проверять на отдельном окружении; при потере файла задание
должно переводиться в явную ошибку (см. DEPLOYMENT.md, раздел 8).

## Фактические ограничения MVP

- **Windows 10/11 не проверялись**: Wails/WebView2, Windows Service, установщик
  и драйверы. Windows adapter — compile-only каркас (`EnumPrintersW`); получение
  capabilities и печать возвращают явную ошибку «не подтверждено spike».
- **Wails matrix**: проверен только Arch/CachyOS (GTK 4.24.2 + WebKitGTK 6.0
  2.54.4). Debian/Ubuntu/Fedora и legacy build tags не проверялись.
- **Физическая печать на Linux**: CUPS адаптер и read-only запросы к локальной
  очереди `DCP-T510W` проверены (26 media sizes, 18 vendor options, defaults
  валидны); реальная подача листа/отмена на физическом принтере в автотестах не
  выполнялась. Submission/status/cancel проверены с fake adapter.
- **Реальный Telegram**: бот и Mini App проверены через fake Telegram Bot API и
  подписанный `initData`; с боевым токеном и в реальном Telegram WebView не
  запускались.
- **TLS/домен**: Caddyfile готов для публичного домена и ACME, но реальный
  сертификат Let's Encrypt в этом окружении не выпускался.
- **Установщики и автозапуск**: `.deb`/`.rpm`/PKGBUILD, Windows `.exe`/`.msi`,
  systemd unit/Windows Service install scripts и автозапуск GUI при входе не
  реализованы; сервис и GUI запускаются командами выше.
- **CI** для Go/TS/OS-матрицы не настроен.
- **Advanced/vendor options** доступны только если адаптер реально прочитал их
  из драйвера (`lpoptions`/IPP); N-up применяется только при поддержке очереди.
- **Оценка физических листов** в UI показывается только когда расчёт надёжен с
  учётом duplex/pages/parity/n-up; для сложных случаев не показывается.
- Лимит входного документа — 20 МБ, как в спецификации.
