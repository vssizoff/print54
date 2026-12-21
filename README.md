# План проекта Telegram-системы печати

Комплект проектной документации.

## Документы

| Файл | Содержание |
|---|---|
| [ARCHITECTURE.md](ARCHITECTURE.md) | Общая архитектура, компоненты, сценарии, машина состояний, ownership, offline lease, безопасность и retention |
| [DATABASE.md](DATABASE.md) | PostgreSQL, SQLite, сущности, индексы, JSONB, миграции и очистка |
| [API.md](API.md) | REST endpoints, Telegram Mini App auth, PC enrollment, WebSocket, события, версии и idempotency |
| [PRINTING.md](PRINTING.md) | Windows/Linux printing adapters, возможности драйверов, настройки и статусы спулера |
| [DEPLOYMENT.md](DEPLOYMENT.md) | Podman Compose, конфигурация, HTTP/HTTPS, Bot API endpoint, установка ПК и backup |
| [AGENT_PROMPT.md](AGENT_PROMPT.md) | Полный промпт агенту-кодеру, этапы разработки, проверки, тесты и критерии готовности |

## Краткое резюме решений

- Сервер: Go + PostgreSQL; Mini App: Vue 3 + TypeScript.
- ПК: Go Print Service + Wails 3/Vue 3 desktop GUI.
- Печать: CUPS/IPP в Linux и Windows Print Spooler APIs в Windows.
- Офисные файлы конвертируются в PDF на сервере через LibreOffice headless.
- Исходные файлы до 20 МБ; стандартный Telegram Bot API, внешний Bot API endpoint настраиваемый.
- Фоновая служба ПК получает задания и синхронизируется с сервером; печать запускается только оператором в GUI.
- PostgreSQL — глобальное состояние, SQLite — локальная очередь и offline outbox. Последние настройки пользователя для конкретного принтера предлагаются повторно только при совпадающем capability hash.
- Серверный стек запускается `podman-compose up -d`.

## Что обязательно проверить до полноценной реализации

1. Wails 3 на конкретных целевых версиях Debian/Ubuntu/Fedora/Arch.
2. Реальную передачу PDF и настройки драйверов на Windows 10/11.
3. Доступность vendor-specific options через Windows PrintCapabilities/DEVMODE и CUPS/IPP.
4. Offline ownership/lease при сетевых разрывах.
5. Конвертацию различных DOC/DOCX/ODT с кириллицей.

Эти проверки подробно описаны в `AGENT_PROMPT.md` и `PRINTING.md`.
