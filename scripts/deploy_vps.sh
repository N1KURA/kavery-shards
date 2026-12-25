#!/usr/bin/env bash
# ═══════════════════════════════════════════════════════════════════════════
# Развёртывание сервера Shards на Linux VPS (пилот: VPS 92.242.61.243).
#
# Что делает (идемпотентно — можно запускать повторно):
#   [1/6] ставит Go 1.22, если его нет (tarball с go.dev, PATH через .bashrc)
#   [2/6] собирает server/ → /opt/kavery-shards/shards + kavery-keygen
#   [3/6] генерирует ключ сервера Shards (если ещё нет) → server_key.hex
#   [4/6] пишет /opt/kavery-shards/shards.env (STORE=memory, демо-парк OSM)
#   [5/6] ставит systemd-юнит shards.service (0.0.0.0:8080) и запускает
#   [6/6] проверяет баланс адреса и печатает команду пополнения (≥1 нит)
#
# Запуск (в корне репозитория на VPS):
#   sudo ./scripts/deploy_vps.sh
#
# Переменные окружения (можно переопределить перед запуском):
#   KAVERY_NODES=http://92.242.61.243:7000   узел Kavery для батчей
#       (если узел на этом же VPS — быстрее http://127.0.0.1:7000)
#   OSM_DEMO_CENTER="55.75,37.61"            демо-парк ~1 км вокруг точки
#   SHARDS_PORT=8080                          порт (телефон: http://IP_VPS:8080)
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
OSM_DEMO_CENTER="${OSM_DEMO_CENTER:-55.75,37.61}"
SHARDS_PORT="${SHARDS_PORT:-8080}"

[ "$(id -u)" = 0 ] || { echo "✗ Запускай от root: sudo ./scripts/deploy_vps.sh"; exit 1; }
REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
SERVER_DIR=$REPO_ROOT/server
[ -d "$SERVER_DIR" ] || { echo "✗ Не найден $SERVER_DIR — запускай из корня репозитория"; exit 1; }

# ── [1/6] Go ────────────────────────────────────────────────────────────────
if ! command -v go >/dev/null 2>&1; then
  echo "[1/6] Ставлю Go $GO_VERSION…"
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
  echo "[1/6] Go уже есть: $(go version)"
  export PATH=$PATH:/usr/local/go/bin
fi

# ── [2/6] Сборка ────────────────────────────────────────────────────────────
echo "[2/6] Собираю сервер Shards…"
mkdir -p "$APP_DIR"
(cd "$SERVER_DIR" \
  && go build -o "$APP_DIR/shards" ./cmd/shards \
  && go build -o "$APP_DIR/kavery-keygen" ./cmd/kavery-keygen)
echo "      бинарники: $APP_DIR/shards, $APP_DIR/kavery-keygen"

# ── [3/6] Ключ сервера Shards (НЕ валидаторский, ТЗ 11.2) ───────────────────
FRESH_KEY=0
if [ ! -s "$KEY_FILE" ]; then
  echo "[3/6] Генерирую ключ сервера Shards…"
  OUT=$("$APP_DIR/kavery-keygen")
  KEY=$(printf '%s\n' "$OUT" | sed -n 's/^SERVER_KEY_HEX=//p')
  ADDR=$(printf '%s\n' "$OUT" | sed -n 's/^SERVER_ADDR=//p')
  printf '%s\n%s\n' "$KEY" "$ADDR" > "$KEY_FILE"
  chmod 600 "$KEY_FILE"
  FRESH_KEY=1
else
  echo "[3/6] Ключ уже есть: $KEY_FILE"
  KEY=$(sed -n 1p "$KEY_FILE")
  ADDR=$(sed -n 2p "$KEY_FILE")
fi

# ── [4/6] env-файл ──────────────────────────────────────────────────────────
if [ ! -s "$ENV_FILE" ]; then
  echo "[4/6] Пишу $ENV_FILE…"
  JWT=$(head -c 32 /dev/urandom | base64 | tr -d '+/=')
  cat > "$ENV_FILE" <<EOF
# Kavery Shards — конфиг (systemd EnvironmentFile)
SHARDS_PORT=$SHARDS_PORT
STORE=memory
CACHE=memory
JWT_SECRET=$JWT
SERVER_KEY_HEX=$KEY
KAVERY_NODES=$KAVERY_NODES
OSM_DEMO_CENTER=$OSM_DEMO_CENTER
BATCH_INTERVAL=1m
EOF
  chmod 600 "$ENV_FILE"
else
  echo "[4/6] $ENV_FILE уже есть — обновляю только SERVER_KEY_HEX"
  sed -i "s/^SERVER_KEY_HEX=.*/SERVER_KEY_HEX=$KEY/" "$ENV_FILE"
fi

# ── [5/6] systemd ───────────────────────────────────────────────────────────
echo "[5/6] Ставлю systemd-юнит и запускаю…"
cat > "/etc/systemd/system/$SERVICE" <<EOF
[Unit]
Description=Kavery Shards server (MVP-1)
After=network-online.target
Wants=network-online.target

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

# ── [6/6] Баланс + инструкция пополнения ────────────────────────────────────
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
echo ""
if [ "$BAL" -lt 1 ]; then
  echo "ПОПОЛНИ адрес на 1+ нит с существующего аккаунта (родной CLI узла):"
  echo ""
  echo "  kavery send --api $KAVERY_NODES --key 1 --to $ADDR --amount 0.001 --fee 0"
  echo ""
  echo "  (--key 1 — встроенный dev-ключ узла с genesis-балансом;"
  echo "   свой аккаунт: --key <hex32 приватного ключа>;"
  echo "   --amount 0.001 KERY = 1000 нит; restарт сервера не нужен —"
  echo "   батчер сам начнёт фиксировать после пополнения)"
fi
echo ""
echo "Логи сервера:   journalctl -u $SERVICE -f"
echo "Здоровье:       curl http://127.0.0.1:$SHARDS_PORT/health"
echo "════════════════════════════════════════════════════════════════════"
