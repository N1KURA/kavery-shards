#!/usr/bin/env bash
# ═══════════════════════════════════════════════════════════════════════════
# Импорт OSM-района в PostGIS через Overpass API (предзаполнение кэша).
#
# Основной путь — ДИНАМИЧЕСКИЙ: сервер сам тянет OSM по bbox вокруг GPS
# каждого игрока (server/internal/osmfetch). Этот скрипт нужен, чтобы
# заранее залить район (например, перед массовым событием).
#
# Использование:
#   DATABASE_URL=postgres://shards:…@127.0.0.1:5432/shards \
#     ./scripts/osm_import.sh <lat> <lng> [radius_m]
#
# Координаты передаются ТОЛЬКО аргументами оператора — внутри скрипта,
# в коде и в env фиксированных координат нет.
# ═══════════════════════════════════════════════════════════════════════════
set -euo pipefail

LAT="${1:?Использование: osm_import.sh <lat> <lng> [radius_m]}"
LNG="${2:?Использование: osm_import.sh <lat> <lng> [radius_m]}"
R="${3:-}"

SERVER_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../server" && pwd)"
[ -d "$SERVER_DIR" ] || { echo "✗ не найден $SERVER_DIR"; exit 1; }

if ! command -v go >/dev/null 2>&1; then
  [ -x /usr/local/go/bin/go ] && export PATH="$PATH:/usr/local/go/bin"
fi

if [ -n "$R" ]; then
  (cd "$SERVER_DIR" && go run ./cmd/osmimport -lat "$LAT" -lng "$LNG" -radius "$R")
else
  (cd "$SERVER_DIR" && go run ./cmd/osmimport -lat "$LAT" -lng "$LNG")
fi
