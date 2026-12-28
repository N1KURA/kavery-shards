#!/usr/bin/env bash
# ═══════════════════════════════════════════════════════════════════════════
# Развёртывание сервера Shards на Linux VPS (пилот: VPS 92.242.61.243).
#
# Что делает (идемпотентно — можно запускать повторно):
#   [1/7] ставит Go 1.22, если его нет (tarball с go.dev, PATH через .bashrc)
#   [2/7] собирает server/ → /opt/kavery-shards/shards + kavery-keygen
#   [3/7] генерирует ключ сервера Shards (если ещё нет) → server_key.hex
#   [4/7] ставит PostgreSQL+PostGIS и Redis (системно), создаёт БД/пользователя
#         shards, включает расширение postgis, лёгкий тюнинг под VPS 1 ГБ
#   [5/7] пишет /opt/kavery-shards/shards.env (STORE=postgres, CACHE=redis,
#         MIGRATE=1 — данные переживают рестарт; спавн вокруг GPS активных
#         игроков, фиксированных координат нет, OSM — динамически Overpass;
#         APK_CERT_SHA256/APK_PACKAGE — античит ТЗ п.2)
#   [6/7] ставит systemd-юнит shards.service (0.0.0.0:8080, After=pg,redis)
#   [7/7] проверяет баланс адреса и печатает команду пополнения (≥1 нит)
#
# Запуск (в корне репозитория на VPS):
#   sudo ./scripts/deploy_vps.sh
#
# Переменные окружения (можно переопределить перед запуском):
#   KAVERY_NODES=http://92.242.61.243:7000   узел Kavery для батчей
#       (если узел на этом же VPS — быстрее http://127.0.0.1:7000)
#   SHARDS_PORT=8080                          порт (телефон: http://IP_VPS:8080)
#   APK_PACKAGE=app.kavery.shards.kavery_shards  ожидаемый пакет аттестации
#       (можно несколько через запятую — allowlist)
#   APK_CERT_SHA256=...                       SHA-256 сертификата подписи APK
#
# Телефон подключается по адресу: http://92.242.61.243:8080
# ═══════════════════════════════════════════════════════════════════════════
set -euo pipefail

APP_DIR=/opt/kavery-shards
ENV_FILE=$APP_DIR/shards.env
KEY_FILE=$APP_DIR/server_key.hex
SERVICE=shards.service
GO_VERSION=1.22.12

KAVERY_NODES="${KAVERY_NODES:-http://92.242.61.243:7000}"
SHARDS_PORT="${SHARDS_PORT:-8080}"

# Античит ТЗ п.2/п.2.3: ожидаемый пакет attestationApplicationId (можно
# несколько через запятую) и SHA-256 сертификата подписи APK (fail-closed).
# Дефолты = applicationId клиента и пилотный сертификат из CI (build-apk.yml).
APK_PACKAGE="${APK_PACKAGE:-app.kavery.shards.kavery_shards}"
APK_CERT_SHA256="${APK_CERT_SHA256:-C52CA13B5546EEF933621D0C1A6CD53B4EEDF61531DF89A56AEF32F9AD85CB6F}"

[ "$(id -u)" = 0 ] || { echo "✗ Запускай от root: sudo ./scripts/deploy_vps.sh"; exit 1; }
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SERVER_DIR=$REPO_ROOT/server
[ -d "$SERVER_DIR" ] || { echo "✗ Не найден $SERVER_DIR — запускай из корня репозитория"; exit 1; }

# ── [1/7] Go ────────────────────────────────────────────────────────
if ! command -v go >/dev/null 2>&1; then
  echo "[1/7] Ставлю Go $GO_VERSION…"
  ARCH=$(uname -m)
  case $ARCH in
    x86_64) GA=amd64 ;;
    aarch64) GA=arm64 ;;
    *) echo "✗ Архитектура $ARCH — поставь Go вручную с go.dev"; exit 1 ;;
  esac
  curl -sSLo /tmp/go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-${GA}.tar.gz"
  rm -rf /usr/local/go && tar -C /usr/local -xzf /tmp/go.tgz
  export PATH=$PATH:/usr/local/go/bin
  grep -q '/usr/local/go/bin' /root/.bashrc 2>/dev/null || \
    echo 'export PATH=$PATH:/usr/local/go/bin' >> /root/.bashrc
else
  echo "[1/7] Go уже есть: $(go version)"
  export PATH=$PATH:/usr/local/go/bin
fi

# ── [2/7] Сборка ────────────────────────────────────────────────────
echo "[2/7] Собираю сервер Shards…"
mkdir -p "$APP_DIR"
(cd "$SERVER_DIR" \
  && go build -o "$APP_DIR/shards" ./cmd/shards \
  && go build -o "$APP_DIR/kavery-keygen" ./cmd/kavery-keygen)
echo "      бинарники: $APP_DIR/shards, $APP_DIR/kavery-keygen"

# ── [3/7] Ключ сервера Shards (НЕ валидаторский, ТЗ 11.2) ───────────
FRESH_KEY=0
if [ ! -s "$KEY_FILE" ]; then
  echo "[3/7] Генерирую ключ сервера Shards…"
  OUT=$("$APP_DIR/kavery-keygen")
  KEY=$(printf '%s\n' "$OUT" | sed -n 's/^SERVER_KEY_HEX=//p')
  ADDR=$(printf '%s\n' "$OUT" | sed -n 's/^SERVER_ADDR=//p')
  printf '%s\n%s\n' "$KEY" "$ADDR" > "$KEY_FILE"
  chmod 600 "$KEY_FILE"
  FRESH_KEY=1
else
  echo "[3/7] Ключ уже есть: $KEY_FILE"
  KEY=$(sed -n 1p "$KEY_FILE")
  ADDR=$(sed -n 2p "$KEY_FILE")
fi

# ── [4/7] PostgreSQL+PostGIS и Redis (системно; данные переживают рестарт) ─
echo "[4/7] Ставлю PostgreSQL+PostGIS и Redis…"
export DEBIAN_FRONTEND=noninteractive
apt-get update -y
apt-get install -y --no-install-recommends postgresql postgresql-contrib postgresql-postgis redis-server
PG_VERSION="$(ls /etc/postgresql | head -1)"
systemctl enable --now postgresql >/dev/null 2>&1 || true
systemctl enable --now redis-server >/dev/null 2>&1 || true

# Пользователь и БД shards (пароль генерируется один раз и кладётся в env).
PG_PW_FILE=$APP_DIR/pg_password
if [ ! -s "$PG_PW_FILE" ]; then
  head -c 24 /dev/urandom | base64 | tr -d '+/=' > "$PG_PW_FILE"
  chmod 600 "$PG_PW_FILE"
fi
PG_PW=$(cat "$PG_PW_FILE")
if ! sudo -u postgres psql -tAc "SELECT 1 FROM pg_roles WHERE rolname='shards'" 2>/dev/null | grep -q 1; then
  sudo -u postgres psql -c "CREATE ROLE shards LOGIN PASSWORD '${PG_PW}'"
fi
if ! sudo -u postgres psql -tAc "SELECT 1 FROM pg_database WHERE datname='shards'" 2>/dev/null | grep -q 1; then
  sudo -u postgres createdb -O shards shards
fi
# Расширение postgis требует суперпользователя — создаём заранее (идемпотентно).
sudo -u postgres psql -d shards -c "CREATE EXTENSION IF NOT EXISTS postgis" >/dev/null 2>&1 || true

# Лёгкий тюнинг под VPS 1 ГБ (рядом живёт узел Kavery и другие службы).
cat > "/etc/postgresql/${PG_VERSION}/main/conf.d/shards.conf" <<EOF
# Kavery Shards: профиль для VPS 1 ГБ
shared_buffers = 32MB
max_connections = 15
effective_cache_size = 128MB
work_mem = 4MB
maintenance_work_mem = 32MB
EOF
systemctl restart postgresql 2>/dev/null || true
# Redis: локальный, ограничение памяти (nullifier-кэш дублируется в PostgreSQL).
sed -i 's/^# *maxmemory <bytes>/maxmemory 64mb/; s/^# *maxmemory-policy noeviction/maxmemory-policy allkeys-lru/' /etc/redis/redis.conf 2>/dev/null || true
systemctl restart redis-server 2>/dev/null || true

# ── [5/7] env-файл ──────────────────────────────────────────────────
if [ ! -s "$ENV_FILE" ]; then
  echo "[5/7] Пишу $ENV_FILE…"
  JWT=$(head -c 32 /dev/urandom | base64 | tr -d '+/=')
  cat > "$ENV_FILE" <<EOF
# Kavery Shards — конфиг (systemd EnvironmentFile)
# Спавн глобальный и динамический: вокруг GPS активных игроков;
# фиксированных координат в конфиге нет. OSM — динамически Overpass
# (bbox вокруг игрока, кэш в PostGIS). Данные — в PostgreSQL/Redis.
SHARDS_PORT=$SHARDS_PORT
STORE=postgres
DATABASE_URL=postgres://shards:${PG_PW}@127.0.0.1:5432/shards
MIGRATE=1
CACHE=redis
REDIS_ADDR=127.0.0.1:6379
JWT_SECRET=$JWT
SERVER_KEY_HEX=$KEY
KAVERY_NODES=$KAVERY_NODES
BATCH_INTERVAL=1m
# Античит (ТЗ п.2/п.2.3): сертификат подписи APK (fail-closed) + allowlist
# пакетов attestationApplicationId (через запятую; дефолт = applicationId).
APK_CERT_SHA256=$APK_CERT_SHA256
APK_PACKAGE=$APK_PACKAGE
EOF
  chmod 600 "$ENV_FILE"
else
  echo "[5/7] $ENV_FILE уже есть — обновляю SERVER_KEY_HEX, дополняю APK_CERT_SHA256/APK_PACKAGE"
  sed -i "s/^SERVER_KEY_HEX=.*/SERVER_KEY_HEX=$KEY/" "$ENV_FILE"
  # Античит-ключи добавляются, если отсутствуют; существующие значения
  # НЕ перетираются (что выставил оператор — то и остаётся).
  grep -q '^APK_CERT_SHA256=' "$ENV_FILE" || echo "APK_CERT_SHA256=$APK_CERT_SHA256" >> "$ENV_FILE"
  grep -q '^APK_PACKAGE=' "$ENV_FILE" || echo "APK_PACKAGE=$APK_PACKAGE" >> "$ENV_FILE"
fi

# ── [6/7] systemd ───────────────────────────────────────────────────
echo "[6/7] Ставлю systemd-юнит и запускаю…"
cat > "/etc/systemd/system/$SERVICE" <<EOF
[Unit]
Description=Kavery Shards server (MVP-1)
After=network-online.target postgresql.service redis-server.service
Wants=network-online.target postgresql.service redis-server.service

[Service]
EnvironmentFile=$ENV_FILE
ExecStart=$APP_DIR/shards
WorkingDirectory=$APP_DIR
Restart=always
RestartSec=5
User=root
NoNewPrivileges=true

[Install]
WantedBy=multi-user.target
EOF
systemctl daemon-reload
systemctl enable --now "$SERVICE" >/dev/null 2>&1
sleep 2
systemctl --no-pager -l status "$SERVICE" | head -12 || true

# ── [7/7] Баланс + инструкция пополнения ────────────────────────────
# Правило узла Kavery: сумма перевода > 0. Батч = самоперевод сервера
# amount=1 нит, fee=0 → баланс адреса должен быть ≥ 1 нит.
BAL=$(curl -sS -m 10 "${KAVERY_NODES}/api/address/${ADDR}" 2>/dev/null | \
      grep -o '"balance":[0-9]*' | head -1 | cut -d: -f2 || true)
BAL=${BAL:-0}

echo ""
echo "════════════════════════════════════════════════════════════════════"
echo "Адрес сервера Shards:  $ADDR"
echo "Баланс:                $BAL нит $( [ "$BAL" -ge 1 ] && echo '(пополнен — батчи пойдут)' || echo '(НУЖНО ПОПОЛНИТЬ!)')"
echo "Сервер:                http://0.0.0.0:$SHARDS_PORT (systemd: $SERVICE)"
echo "Телефон подключается:  http://$(curl -sS -m 5 ifconfig.me 2>/dev/null || echo '<IP_VPS>'):$SHARDS_PORT"
echo "Ожидаемый пакет:       $APK_PACKAGE (env APK_PACKAGE, можно несколько через запятую)"
echo "APK_CERT_SHA256:       $APK_CERT_SHA256"
echo ""
if [ "$BAL" -lt 1 ]; then
  echo "ПОПОЛНИ адрес на 1+ нит с существующего аккаунта (родной CLI узла):"
  echo ""
  echo "  kavery send --api $KAVERY_NODES --key 1 --to $ADDR --amount 0.001 --fee 0"
  echo ""
  echo "  (--key 1 — встроенный dev-ключ узла с genesis-балансом;"
  echo "   свой аккаунт: --key <hex32 приватного ключа>;"
  echo "   --amount 0.001 KERY = 1000 нит; рестарт сервера не нужен —"
  echo "   батчер сам начнёт фиксировать после пополнения)"
fi
echo ""
echo "Логи сервера:   journalctl -u $SERVICE -f"
echo "Здоровье:       curl http://127.0.0.1:$SHARDS_PORT/health"
echo "════════════════════════════════════════════════════════════════════"
