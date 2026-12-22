#!/usr/bin/env bash
# Builds Linux install packages for Print54 on the workstation:
#   - DEB      (print54_<version>-1_<arch>.deb)
#   - RPM      (print54-<version>-1.<arch>.rpm)
#   - Arch     (print54-<version>-1-<arch>.pkg.tar.zst built from PKGBUILD)
#
# Usage:
#   ./scripts/build-packages.sh [--deb] [--rpm] [--arch] [--all]
#                               [--skip-build] [--help]
#
# With no target flags all three packages are built.
# Environment:
#   VERSION=0.1.0   package version
#   SKIP_DEPS=1     skip `npm ci` during the desktop build
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

VERSION="${VERSION:-0.1.0}"
BUILD_TARGETS=()
SKIP_BUILD=0

usage() {
  cat <<'EOF'
Сборка установочных пакетов Print54 для Linux.

Использование:
  ./scripts/build-packages.sh [опции]

Опции:
  --deb          собрать только .deb (dpkg-deb)
  --rpm          собрать только .rpm (rpmbuild)
  --arch         собрать только PKGBUILD/.pkg.tar.zst (makepkg)
  --all          собрать все пакеты (по умолчанию)
  --skip-build   не пересобирать бинарники, взять готовые из desktop/*/bin
  -h, --help     показать эту справку

Переменные окружения:
  VERSION=0.1.0  версия пакета (только цифры и точки)
  SKIP_DEPS=1    не запускать npm ci при сборке desktop-компонентов

Результат: dist/
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --deb) BUILD_TARGETS+=("deb") ;;
    --rpm) BUILD_TARGETS+=("rpm") ;;
    --arch) BUILD_TARGETS+=("arch") ;;
    --all) BUILD_TARGETS=("deb" "rpm" "arch") ;;
    --skip-build) SKIP_BUILD=1 ;;
    -h|--help) usage; exit 0 ;;
    *) echo "Ошибка: неизвестный аргумент '$1'." >&2; usage >&2; exit 2 ;;
  esac
  shift
done

if [[ ${#BUILD_TARGETS[@]} -eq 0 ]]; then
  BUILD_TARGETS=("deb" "rpm" "arch")
fi

if [[ ! "$VERSION" =~ ^[0-9]+(\.[0-9]+)*$ ]]; then
  echo "Ошибка: VERSION='$VERSION' должна состоять из цифр и точек, например 0.1.0." >&2
  exit 1
fi

need_cmd() {
  if ! command -v "$1" >/dev/null 2>&1; then
    echo "Ошибка: не найдена команда '$1'." >&2
    exit 1
  fi
}

case "$(uname -m)" in
  x86_64|amd64)
    DEB_ARCH=amd64
    RPM_ARCH=x86_64
    ARCH_ARCH=x86_64
    ;;
  aarch64|arm64)
    DEB_ARCH=arm64
    RPM_ARCH=aarch64
    ARCH_ARCH=aarch64
    ;;
  *)
    echo "Ошибка: неподдерживаемая архитектура $(uname -m)." >&2
    exit 1
    ;;
esac

if [[ "$SKIP_BUILD" != "1" ]]; then
  need_cmd go
  need_cmd node
  need_cmd npm
  need_cmd pkg-config
  echo "==> Сборка Print Service и Desktop GUI"
  ./scripts/build-desktop.sh
fi

SERVICE_BIN="$ROOT/desktop/service/bin/printservice"
GUI_BIN="$ROOT/desktop/app/bin/print54-desktop"
for bin in "$SERVICE_BIN" "$GUI_BIN"; do
  if [[ ! -x "$bin" ]]; then
    echo "Ошибка: не найден исполняемый файл $bin. Соберите его через ./scripts/build-desktop.sh." >&2
    exit 1
  fi
done

DIST="$ROOT/dist"
mkdir -p "$DIST"
BUILD_DIR="$(mktemp -d "${TMPDIR:-/tmp}/print54-packages.XXXXXX")"
trap 'rm -rf "$BUILD_DIR"' EXIT

ROOTFS="$BUILD_DIR/rootfs"
mkdir -p \
  "$ROOTFS/usr/bin" \
  "$ROOTFS/usr/lib/systemd/system" \
  "$ROOTFS/usr/share/applications" \
  "$ROOTFS/usr/share/icons/hicolor" \
  "$ROOTFS/etc/xdg/autostart"

install -m 0755 "$SERVICE_BIN" "$ROOTFS/usr/bin/printservice"
install -m 0755 "$GUI_BIN" "$ROOTFS/usr/bin/print54-desktop"
install -m 0644 packaging/linux/print54.service "$ROOTFS/usr/lib/systemd/system/print54.service"
install -m 0644 packaging/linux/print54.desktop "$ROOTFS/usr/share/applications/print54.desktop"
install -m 0644 packaging/linux/print54-autostart.desktop "$ROOTFS/etc/xdg/autostart/print54-desktop.desktop"
for png in packaging/icons/hicolor/*/apps/print54.png; do
  rel="${png#packaging/icons/}"
  install -Dm0644 "$png" "$ROOTFS/usr/share/icons/$rel"
done

build_deb() {
  need_cmd dpkg-deb
  echo "==> Сборка .deb"
  local deb="$BUILD_DIR/deb"
  mkdir -p "$deb/DEBIAN"
  cp -a "$ROOTFS/." "$deb/"
  local installed_kb
  installed_kb="$(du -sk "$ROOTFS" | awk '{print $1}')"
  sed \
    -e "s/@VERSION@/$VERSION/g" \
    -e "s/@ARCH@/$DEB_ARCH/g" \
    -e "s/@INSTALLED_SIZE@/$installed_kb/g" \
    packaging/linux/deb/control.in > "$deb/DEBIAN/control"
  install -m 0755 packaging/linux/deb/postinst "$deb/DEBIAN/postinst"
  install -m 0755 packaging/linux/deb/prerm "$deb/DEBIAN/prerm"
  install -m 0755 packaging/linux/deb/postrm "$deb/DEBIAN/postrm"
  local out="$DIST/print54_${VERSION}-1_${DEB_ARCH}.deb"
  dpkg-deb --root-owner-group --build "$deb" "$out" >/dev/null
  echo "    $out"
}

build_rpm() {
  need_cmd rpmbuild
  need_cmd tar
  echo "==> Сборка .rpm"
  local rpmtop="$BUILD_DIR/rpmbuild"
  mkdir -p "$rpmtop"/{BUILD,RPMS,SOURCES,SPECS,SRPMS}
  local srcdir="$BUILD_DIR/rpmroot/print54-$VERSION"
  mkdir -p "$srcdir"
  cp -a "$ROOTFS/." "$srcdir/"
  tar -czf "$rpmtop/SOURCES/print54-$VERSION.tar.gz" -C "$BUILD_DIR/rpmroot" "print54-$VERSION"
  sed -e "s/@VERSION@/$VERSION/g" packaging/linux/rpm/print54.spec.in > "$rpmtop/SPECS/print54.spec"
  rpmbuild --define "_topdir $rpmtop" -bb "$rpmtop/SPECS/print54.spec" >/dev/null
  local built
  built="$(find "$rpmtop/RPMS" -type f -name 'print54-*.rpm' | head -n 1)"
  if [[ -z "$built" ]]; then
    echo "Ошибка: rpmbuild не создал пакет." >&2
    exit 1
  fi
  local out="$DIST/print54-${VERSION}-1.${RPM_ARCH}.rpm"
  cp "$built" "$out"
  echo "    $out"
}

build_arch() {
  need_cmd makepkg
  need_cmd tar
  echo "==> Сборка PKGBUILD (.pkg.tar.zst)"
  if [[ "${EUID:-$(id -u)}" -eq 0 ]]; then
    echo "Ошибка: makepkg нельзя запускать от root. Запустите скрипт от обычного пользователя." >&2
    exit 1
  fi
  local archdir="$BUILD_DIR/arch"
  mkdir -p "$archdir"
  tar -cf "$archdir/rootfs.tar" -C "$ROOTFS" .
  sed -e "s/@PKGVER@/$VERSION/g" -e "s/@ARCH@/$ARCH_ARCH/g" \
    packaging/linux/PKGBUILD.in > "$archdir/PKGBUILD"
  cp packaging/linux/print54.install "$archdir/print54.install"
  (
    cd "$archdir"
    PKGEXT=".pkg.tar.zst" makepkg --noconfirm --nodeps --force >/dev/null
  )
  local built
  built="$(find "$archdir" -maxdepth 1 -type f -name 'print54-*.pkg.tar.zst' | head -n 1)"
  if [[ -z "$built" ]]; then
    echo "Ошибка: makepkg не создал пакет." >&2
    exit 1
  fi
  local out="$DIST/print54-${VERSION}-1-${ARCH_ARCH}.pkg.tar.zst"
  cp "$built" "$out"
  echo "    $out"
}

for target in "${BUILD_TARGETS[@]}"; do
  case "$target" in
    deb) build_deb ;;
    rpm) build_rpm ;;
    arch) build_arch ;;
  esac
done

echo
echo "Готово. Пакеты находятся в $DIST:"
ls -lh "$DIST"/print54* 2>/dev/null || true
