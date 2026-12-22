#!/usr/bin/env bash
# Builds the Print54 desktop components on a workstation:
#   - desktop/service/bin/printservice           (local Print Service)
#   - desktop/app/bin/print54-desktop            (Wails 3 GUI)
#
# Usage: ./scripts/build-desktop.sh
# Optional env:
#   SKIP_DEPS=1  skip `npm ci` (use when node_modules is already up to date)
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Ошибка: не найдена команда '$1'." >&2
    exit 1
  fi
}

need_cmd go
need_cmd node
need_cmd npm
need_cmd pkg-config

if [[ "$(uname -s)" == "Linux" ]]; then
  need_cmd gcc
  if ! pkg-config --exists gtk4 webkitgtk-6.0; then
    cat >&2 <<'MSG'
Ошибка: для Wails 3 (Linux) нужны GTK4 и WebKitGTK 6.0.
Установите зависимости, например:
  Fedora:        sudo dnf install gtk4-devel webkitgtk6.0-devel gcc pkgconf-pkg-config
  Debian/Ubuntu: sudo apt install build-essential pkg-config libgtk-4-dev libwebkitgtk-6.0-dev
  Arch/CachyOS:  sudo pacman -S base-devel pkgconf gtk4 webkitgtk-6.0
MSG
    exit 1
  fi
fi

echo "==> Текущие версии"
go version
node --version
npm --version

echo "==> Установка npm-зависимостей"
if [[ "${SKIP_DEPS:-0}" != "1" ]]; then
  npm ci
else
  echo "пропущено (SKIP_DEPS=1)"
fi

echo "==> Сборка frontend desktop GUI"
npm run build:desktop-ui

mkdir -p desktop/service/bin desktop/app/bin

echo "==> Сборка Print Service"
(
  cd desktop/service
  CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o bin/printservice ./cmd/printservice
)

echo "==> Сборка Desktop GUI (Wails 3)"
(
  cd desktop/app
  CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o bin/print54-desktop .
)

echo
echo "Готово:"
echo "  $ROOT/desktop/service/bin/printservice"
echo "  $ROOT/desktop/app/bin/print54-desktop"
