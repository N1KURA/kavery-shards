#!/usr/bin/env bash
# ═══════════════════════════════════════════════════════════════════════════
# Kavery Shards MVP-1 — проверка OSM/PostGIS одним запуском (Вариант «без возни»).
#
# Что делает:
#   1. Поднимает PostgreSQL/PostGIS в Docker (или использует уже поднятый:
#      задайте переменную SHARDS_DSN=postgres://…, и Docker для базы не нужен).
#   2. Запускает настоящий тест TestOSMSpawnSafety из server/ ВНУТРИ Docker
#      (Go отдельно ставить не нужно). Тест вставляет демо-район: парк, вода,
#      трасса, стройка — и проверяет правила ТЗ 1.2/3.1/13.
#   3. Печатает итог простыми словами: «парк — можно», «вода — нельзя» и т.д.
#
# Свой район (необязательно): передайте путь к выгрузке OpenStreetMap (.osm.pbf):
#   ./check_safety.sh /path/to/moscow-latest.osm.pbf
# Район будет импортирован (osm2pgsql внутри контейнера) и посчитаны зоны.
# Выгрузки регионов: https://download.geofabrik.de (например,
# russia/central-fed-district… файл города в папке сайта).
#
# Остановить базу после проверки:  docker rm -f kavery-shards-safety
# ═══════════════════════════════════════════════════════════════════════════
set -uo pipefail

PROJECT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SERVER_DIR="$PROJECT_DIR/server"
CONTAINER="kavery-shards-safety"
NET="kavery-safety-net"
PORT="${SHARDS_PORT:-54329}"
PBF="${1:-}"

say() { printf '%s\n' "$*"; }

# ── 0. Docker доступен? ──
if [ -z "${SHARDS_DSN:-}" ]; then
  if ! docker info >/dev/null 2>&1; then
    say ""
    say "✗ Docker не запущен (или не установлен)."
    say "  Установите Docker Desktop и запустите его:"
    say "  • Windows/macOS: https://www.docker.com/products/docker-desktop/"
    say "    (после установки откройте Docker Desktop и дождитесь статуса Running)"
    say "  • Linux: sudo apt install docker.io && sudo usermod -aG docker \$USER"
    say ""
    say "Без Docker проверить реальный OSM/PostGIS нельзя."
    say "Что остаётся: сервер в режиме STORE=memory работает на встроенном"
    say "демо-парке (без карты), а юнит-тесты spawn/OSM идут без PostGIS."
    exit 1
  fi
fi

# ── 1. База ──
if [ -n "${SHARDS_DSN:-}" ]; then
  say "[1/4] использую готовую базу из SHARDS_DSN"
  DSN="$SHARDS_DSN"
else
  say "[1/4] поднимаю PostgreSQL/PostGIS в Docker (контейнер $CONTAINER, порт $PORT)"
  docker network create "$NET" >/dev/null 2>&1 || true
  if ! docker inspect "$CONTAINER" >/dev/null 2>&1; then
    docker run -d --name "$CONTAINER" --network "$NET" \
      -e POSTGRES_DB=shards -e POSTGRES_USER=shards -e POSTGRES_PASSWORD=shards-dev \
      -p "$PORT":5432 postgis/postgis:15-3.4 >/dev/null || {
      say "✗ не удалось запустить контейнер postgis/postgis:15-3.4"; exit 1; }
  else
    docker start "$CONTAINER" >/dev/null
  fi
  say "      жду готовности базы (до 60 с)…"
  ok=""
  for _ in $(seq 1 60); do
    if docker exec "$CONTAINER" pg_isready -U shards -d shards >/dev/null 2>&1; then ok=1; break; fi
    sleep 1
  done
  if [ -z "$ok" ]; then
    say "✗ база не поднялась за 60 с. Лог: docker logs $CONTAINER"
    exit 1
  fi
  DSN="postgres://shards:shards-dev@pg:5432/shards"
fi

# ── 2. Настоящий тест безопасности (Go внутри Docker, ставить Go не нужно) ──
say "[2/4] запускаю TestOSMSpawnSafety (демо-район: парк / вода / трасса / стройка)…"
TEST_LOG="$(mktemp /tmp/kavery-safety.XXXXXX.log)"
if [ -n "${SHARDS_DSN:-}" ]; then
  # База вне Docker: Go нужен локально (только в этом варианте).
  if ! command -v go >/dev/null 2>&1; then
    say "✗ не найден Go. Либо запустите без SHARDS_DSN (Docker сам поставит всё внутри),"
    say "  либо установите Go: https://go.dev/dl/"
    exit 1
  fi
  (cd "$SERVER_DIR" && KAVERY_OSM_TEST_DSN="$DSN" go test ./internal/store/pg/ -run TestOSMSpawnSafety -v) \
    > "$TEST_LOG" 2>&1
  TEST_CODE=$?
else
  docker run --rm --network "$NET" \
    -v "$SERVER_DIR":/app -w /app \
    -e KAVERY_OSM_TEST_DSN="$DSN" \
    -v kavery-go-mod-cache:/go/pkg/mod \
    -v kavery-go-build-cache:/root/.cache/go-build \
    golang:1.22 \
    go test ./internal/store/pg/ -run TestOSMSpawnSafety -v > "$TEST_LOG" 2>&1
  TEST_CODE=$?
fi

say "[3/4] результат:"
if [ "$TEST_CODE" = "0" ] && grep -q "PASS" "$TEST_LOG"; then
  say ""
  say "  ✅  ПАРК    — МОЖНО:   осколок в парке создаётся (пешеходная зона, освещён)"
  say "  ✅  ВОДА    — НЕЛЬЗЯ: спавн в воде отклонён"
  say "  ✅  ДОРОГА  — НЕЛЬЗЯ: спавн на трассе отклонён"
  say "  ✅  СТРОЙКА — НЕЛЬЗЯ: спавн на стройке отклонён"
  say "  ✅  пустой район (нет данных OSM) — спавнов нет (критерий ТЗ 13)"
  say ""
  say "  Итог: правила безопасности OSM работают. Осколки появляются только"
  say "  в пешеходных зонах — парках, дворах, на тротуарах."
  say ""
else
  say ""
  say "  ❌ ПРОВЕРКА НЕ ПРОЙДЕНА — вывод теста:"
  say "  ─────────────────────────────────────────"
  tail -30 "$TEST_LOG" | sed 's/^/  /'
  say "  ─────────────────────────────────────────"
  exit 1
fi

# ── 3. Свой район (.osm.pbf) — импорт и подсчёт зон ──
if [ -n "$PBF" ]; then
  if [ ! -f "$PBF" ]; then
    say "✗ файл не найден: $PBF"; exit 1
  fi
  if [ -n "${SHARDS_DSN:-}" ]; then
    say "✗ импорт .osm.pbf поддержан только для базы в Docker (запустите без SHARDS_DSN)"
    exit 1
  fi
  say "[4/4] импортирую ваш район: $(basename "$PBF") (несколько минут)…"
  docker cp "$PBF" "$CONTAINER:/tmp/region.osm.pbf"
  docker exec "$CONTAINER" bash -c "apt-get update -qq && apt-get install -y -qq osm2pgsql >/dev/null 2>&1" || {
    say "✗ не удалось поставить osm2pgsql внутри контейнера"; exit 1; }
  docker exec "$CONTAINER" bash -c \
    'osm2pgsql --create --slim --drop --hstore --latlong \
       --database "postgres://shards:shards-dev@localhost:5432/shards" /tmp/region.osm.pbf' \
    | tail -3 || { say "✗ osm2pgsql вернул ошибку"; exit 1; }

  # Заливка osm_* таблиц — общий файл scripts/osm_fill.sql (тот же
  # пайплайн, что scripts/osm_import.sh).
  docker exec -i "$CONTAINER" psql -U shards -d shards -v ON_ERROR_STOP=1 -q \
    < "$PROJECT_DIR/scripts/osm_fill.sql" || {
    say "✗ SQL-заливка зон не удалась"; exit 1; }

  PARKS=$(docker exec "$CONTAINER" psql -U shards -d shards -tAc "SELECT count(*) FROM osm_pedestrian_zones")
  EXCL=$(docker exec "$CONTAINER" psql -U shards -d shards -tAc "SELECT count(*) FROM osm_exclusions")
  FOOT=$(docker exec "$CONTAINER" psql -U shards -d shards -tAc "SELECT count(*) FROM osm_footways")
  say ""
  say "  В вашем районе по данным OpenStreetMap:"
  say "  • пешеходных зон (парки, площади, пешеходные улицы): $PARKS"
  say "  • запретных зон (вода, трассы, стройки, промзоны, военные): $EXCL"
  say "  • пешеходных путей (тротуары, дорожки): $FOOT"
  say ""
  if [ "$PARKS" = "0" ]; then
    say "  ⚠ Пешеходных зон 0 — в этом районе осколки появляться не будут"
    say "    (критерий ТЗ 13: нет данных OSM — нет спавна)."
  else
    say "  Готово: сервер в режиме STORE=postgres с этим районом будет спавнить"
    say "  осколки только в пешеходных зонах."
  fi
else
  say "[4/4] свой район не задан — пропускаю импорт (.osm.pbf)."
  say "      Проверить свой район:  ./check_safety.sh /путь/к/району.osm.pbf"
fi

say ""
say "База оставлена запущена (порт $PORT). Остановить и удалить:"
say "  docker rm -f $CONTAINER && docker network rm $NET"
say ""
