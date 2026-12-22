# Развёртывание и конфигурация

**Версия:** 1.0  
**Цель:** запуск серверного комплекса одной командой `podman-compose up -d` и отдельная установка агентов на ПК печати.

## 1. Компоненты серверной установки

Стандартный Compose-проект содержит:

| Сервис | Назначение | Публичный порт |
|---|---|---|
| `server` | Go backend, Telegram bot, REST API, WebSocket, workers | Только внутренний; наружу через proxy или напрямую в локальной сети |
| `db` | PostgreSQL | Нет |
| `converter` | LibreOffice headless и обработка изображений/PDF | Нет |
| `caddy` | Reverse proxy и автоматический TLS при заданном публичном домене | 80, 443 |

Файловое хранилище — отдельный persistent volume или настроенный host directory; отдельный S3-сервис не требуется.

Telegram Bot API не запускается в Compose по умолчанию. Используется стандартный облачный API Telegram. Конфигурация позволяет указывать `api_base_url` и, при необходимости, отдельный `file_base_url`, поэтому локальный Bot API Server можно развернуть отдельно, в том числе на другом сервере.

## 2. Требования хоста

- Linux-сервер с Podman.
- Установленный Compose provider: `podman-compose` либо поддерживаемый провайдер для `podman compose`.
- Достаточно места под PostgreSQL и временные файлы конвертации.
- Для публичного HTTPS: DNS-имя, указывающее на сервер, и возможность принять входящие соединения 80/443.
- Исходящий доступ сервера к Telegram Bot API.
- Резервное копирование БД и каталога файлов.

`podman compose` является обёрткой над внешним Compose provider. В инструкции установки следует проверить наличие нужного provider и его версию.

## 3. Однокомандный запуск

В стандартной поставке:

```bash
cp .env.example .env
# заполнить обязательные секреты и адреса в .env/config
podman-compose up -d
```

После первичной настройки дальнейшие запуски/обновления стека выполняются одной командой:

```bash
podman-compose up -d
```

Контейнер backend при старте проверяет соединение с PostgreSQL, применяет миграции и только после успеха начинает принимать запросы. Зависимости `db` и `converter` должны иметь healthchecks; backend не должен бесконечно запускаться в частично готовом состоянии.

ПК печати устанавливаются отдельно на каждом рабочем компьютере. Под «одной командой» понимается запуск всего серверного Compose-комплекса, а не установка desktop-agent на внешние ПК.

## 4. Структура каталога сервера

```text
print-server/
├── compose.yaml
├── Caddyfile
├── .env
├── .env.example
├── config/
│   └── server.yaml
├── data/
│   └── files/                 # можно заменить отдельным host mount
├── backups/
└── README.md
```

Не коммитить `.env`, `server.yaml` с секретами, PostgreSQL volume, реальные файлы пользователей и TLS private keys.

## 5. Конфигурация сервера

Пример `config/server.yaml`:

```yaml
server:
  listen_address: "0.0.0.0:8080"
  public_base_url: "https://print.example.org"
  allow_plain_http: false
  request_timeout: "60s"

telegram:
  bot_token_env: "TELEGRAM_BOT_TOKEN"
  api_base_url: "https://api.telegram.org"
  file_base_url: ""              # пусто = стандартный file endpoint
  admin_ids:
    - 123456789
    - 987654321
  mini_app_path: "/miniapp/"
  polling_timeout: "50s"

storage:
  type: "filesystem"
  root: "/var/lib/print-server/files"
  max_source_file_bytes: 20000000

jobs:
  expiration_days: 7
  expiration_warning_hours: 24
  history_days: 90
  media_group_quiet_period: "2s"

devices:
  heartbeat_interval: "15s"
  connection_lease: "45s"
  reconnect_min: "1s"
  reconnect_max: "60s"

database:
  url_env: "DATABASE_URL"

converter:
  endpoint: "http://converter:8090"
  timeout: "120s"
  max_parallel_jobs: 2
```

Пример `.env`:

```dotenv
TELEGRAM_BOT_TOKEN=replace-me
DATABASE_URL=postgres://printapp:replace-me@db:5432/printapp?sslmode=disable
POSTGRES_USER=printapp
POSTGRES_PASSWORD=replace-me
POSTGRES_DB=printapp
PUBLIC_DOMAIN=print.example.org
ACME_EMAIL=admin@example.org
```

Точные имена переменных и схема Compose должны совпадать с реализацией; приведённый пример задаёт контракт.

### 5.1. Telegram Bot API на другом сервере

Стандартные значения:

```yaml
telegram:
  api_base_url: "https://api.telegram.org"
  file_base_url: ""
```

Для собственного Bot API Server указать его доступный backend URL и file URL, если endpoint скачивания отличается от стандартного. Важно, чтобы именно центральный backend имел TCP-доступ к этим адресам. Сам Bot API Server может находиться вне Compose и даже на другой машине.

Ограничение приложения остаётся 20 МБ в первой версии. Наличие внешнего Bot API Server не увеличивает лимит приложения автоматически.

### 5.2. Конфигурация администраторов

`admin_ids` — список числовых Telegram ID. Не использовать username как ключ. Изменение состава администраторов требует обновления конфигурации и перезапуска backend.

## 6. HTTP и HTTPS

Поддерживаются оба режима:

### Публичный сервер

- Caddy принимает 80/443.
- Для домена автоматизируется получение и продление TLS-сертификата.
- `public_base_url` задаётся как `https://...`.
- Telegram Mini App публикуется по HTTPS.
- ПК печати подключаются к HTTPS URL.

### Локальная сеть / VPN

- Разрешается HTTP, если в конфигурации явно включено `allow_plain_http: true`.
- Не использовать открытый HTTP через недоверенный Интернет: он не защищает содержимое документов и секреты устройств от перехвата.
- Если TLS завершается на внешнем reverse proxy, Caddy можно отключить/не запускать, а backend оставить во внутренней сети Compose. Нужно корректно настроить trusted proxy headers и внешний `public_base_url`.

## 7. Вынесение хранилища и компонентов

- Файловое хранилище по умолчанию — локальный persistent volume.
- Каталог может быть заменён host bind mount на отдельный диск/NAS.
- PostgreSQL может быть вынесен на отдельный сервер через `DATABASE_URL`, если сеть и резервное копирование настроены.
- Telegram Bot API Server — внешний endpoint через конфигурацию.
- Внешний reverse proxy допускается; в этом режиме Caddy не обязателен.
- Не добавлять Redis/RabbitMQ в стандартный Compose.

## 8. Резервное копирование

Минимум:

1. Регулярный `pg_dump` PostgreSQL.
2. Согласованная резервная копия файлового каталога.
3. Конфигурация без секретов или отдельное защищённое копирование секретов.
4. Проверка восстановления на тестовом окружении.

Для консистентного восстановления файлов и БД использовать согласованное окно/снапшот либо хранить связь с объектами так, чтобы потерянные файлы выявлялись и задания переводились в явную ошибку, а не падали неопределённо.

## 9. Установка ПК печати

### Windows 10/11

- NSIS-установщик `Print54-Setup-<version>.exe` (собирается на Windows через
  `scripts/build-windows.ps1`, шаблон `packaging/windows/installer.nsi`).
- Устанавливает Print Service как Windows Service `Print54Service` с
  автозапуском.
- Создаёт/настраивает каталог `%ProgramData%/Print54/` с ACL только для SYSTEM
  и Administrators.
- Устанавливает Print Desktop для пользовательской сессии и автозапуска при входе.
- Проверяет наличие WebView2 Runtime для Wails (при сборке можно встроить
  Evergreen Bootstrapper).
- Принтеры не устанавливает и не ищет; использует системные очереди.

### Debian/Ubuntu

- Пакет `.deb` (собирается `scripts/build-packages.sh --deb`).
- Устанавливает Print Service как systemd system service `print54.service`.
- Создаёт `/var/lib/print54/` и локальный IPC socket `/run/print54/printservice.sock`.
- Добавляет desktop autostart/пользовательский запуск GUI при входе через
  `/etc/xdg/autostart/print54-desktop.desktop`.
- Использует установленный CUPS.
- Указывает/проверяет GTK/WebKitGTK runtime для Wails.

### Fedora

- Пакет `.rpm` (собирается `scripts/build-packages.sh --rpm`), systemd service,
  CUPS и WebView dependencies.

### Arch/CachyOS

- PKGBUILD и `.pkg.tar.zst` (собираются `scripts/build-packages.sh --arch`),
  systemd service, CUPS и WebView dependencies.

### Wails/Linux compatibility

Основная цель Wails 3 требует GTK4 + WebKitGTK 6.0. Это нужно учитывать при выборе поддерживаемых версий дистрибутивов. Для Debian 12/Ubuntu 22.04 может потребоваться legacy build tag Wails 3.0.x; его нельзя считать бессрочной стратегией, поскольку поддержка legacy варианта зависит от версии Wails. Матрицу проверять CI на конкретных целевых релизах.

## 10. Регистрация ПК

1. Администратор в Telegram выбирает «Добавить ПК».
2. Бот генерирует случайный одноразовый токен, показывает его администратору и сохраняет только хэш.
3. Токен действует 24 часа и используется один раз.
4. На ПК администратор вводит server URL и enrollment token в desktop GUI Print54 (регистрация выполняется через UI, CLI-команды enroll нет).
5. Print Service регистрирует ПК, генерирует индивидуальный credential, сохраняет его защищённо.
6. Сервер регистрирует ПК и выдаёт настройки синхронизации.
7. В Telegram ПК появляется в списке устройств.
8. Оператор задаёт отображаемое имя ПК и включает публикацию нужных принтеров; название принтера редактируется только локально.

## 11. Обслуживание

- Логи JSON в stdout контейнеров; не логировать bot token, device secret, initData целиком и содержимое документов.
- Health endpoint backend доступен только healthcheck/reverse proxy.
- PostgreSQL не публиковать наружу по умолчанию.
- Converter не публиковать наружу и запускать с ограниченными ресурсами.
- Файлы временной конвертации очищать после успеха/ошибки.
- Compose volume данные не удалять при обычном `down`; удаление volume — отдельная разрушительная операция.
- Обновление сервера — обновить image/build, затем `podman-compose up -d`; миграции должны быть backward-safe настолько, насколько возможно.
- Автоматическое обновление desktop-клиента не входит в первую версию.

## 12. Официальные источники

- Podman Compose: https://docs.podman.io/en/stable/markdown/podman-compose.1.html
- Wails v3 status: https://v3.wails.io/status/
- Wails v3 installation: https://v3.wails.io/installation/
- Telegram Bot API: https://core.telegram.org/bots/api
- Telegram Mini Apps: https://core.telegram.org/bots/webapps
