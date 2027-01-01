# Kavery Shards MVP-1 — реализация Этапов 0–1 (ТЗ v1.1) + античит-контур

Реализация по ТЗ «Kavery Shards (OrbFind) — MVP-1» v1.1: серверный контур (Go),
схема PostgreSQL/PostGIS, OSM-пайплайн, каркас Flutter-клиента, **проверенная
live-интеграция с реальным узлом Kavery 1.5.11.12** и **античит-контур
«закрыть читерство и несанкционированный спавн»**: выплаты KERY только за
доказанный реальный поход (TEE-аттестация APK, персональные спавны, трасса
12–20 точек, датчики, флаги/теневой бан).

## Античит: выплаты KERY только за доказанный реальный поход (ТЗ п.1–12)

### Что запрещено (критерий приёмки)

Без **валидной аппаратной TEE-аттестации APK**, без **10–20 реальных точек
движения 5+ м**, без **датчиков** и с любым признаком **mock/root/эмулятора** —
`scan`, `attestation`, начисление баланса и payout невозможны; попытка даёт
отказ (403/422 с машиночитаемым `code`) и **флаг**. Три флага → теневой бан
(`403 shadowbanned`), выплаты заморожены. `trace_incomplete` как путь к награде
удалён полностью (`422 trace_incomplete_not_allowed`).

### Сервер (Go, `server/internal/`)

| Компонент | Что делает | Где |
|---|---|---|
| TEE-верификатор | цепочка X.509 до вшитого корня Google (RSA+ECDSA; тестовый корень — только через env ATTEST_TEST_ROOT_PEM), разбор KeyDescription (OID 1.3.6.1.4.1.11129.2.1.17): challenge байт-в-байт, securityLevel TEE/StrongBox (Software → 403 tee_required), verified boot, пакет + SHA-256 сертификата подписи APK, подпись challenge листовым ключом | `internal/tee/` |
| Challenge-стор | одноразовые challenge (TTL 60 с, kind register/device_proof/attestation, привязка user+spawn; потребление атомарно — только при успехе) | `internal/challenge/` |
| tracecheck | 12–20 точек × 250 мс: dt 150–1000 мс, окно 2.5–6 с, скорость шага 0.2–2.8 м/с, путь ≥5 м, финал ≤30 м от осколка, приближение ≥5 м, скачки >35 м запрещены, acc 5–14 м/с² у ≥90% точек + std ≥0.25, gyro/mag не константны, heading ∈ [0,360) (поворот за шаг НЕ гейтится — на шаге 250 мс шум GPS ≥ смещению пешехода, честный разворот 180° превышал бы любой порог) | `internal/tracecheck/` |
| Персональные спавны | spawns.user_id = владельцу; `/spawns/nearby` — только свои; чужой spawn → 403 foreign_spawn + флаг; ≤1 активный, cooldown 120 с, ≤1 скан/15 с, ≤20/час на район, анти-кластер 200 м | `internal/spawn/` |
| Флаги/теневой бан | trace_incomplete, mock_location, foreign_spawn, bad_device_attestation, trace_too_short, teleport, no_movement, sensors_static, impossible_speed, replay, скан без device_proof → attempt_flags++; ≥3 → shadowban (403), выплаты queued/pending_address → failed (заморозка до ручного разбора) | `internal/anticheat/`, `internal/attestation/` |
| Гейтинг выплат | payout создаётся ТОЛЬКО после всех проверок при attestation.verified=true, флаги пусты, mock=false, trace_incomplete=false; несёт attestation_id для трассируемости; воркер не отправляет выплаты забаненным | `internal/payout/` |
| Play Integrity (опционально) | при PLAY_INTEGRITY_PROJECT_ID + PLAY_INTEGRITY_SA_JSON — требование MEETS_DEVICE_INTEGRITY; без GCP-ключей не блокирует MVP | `internal/playintegrity/` |

### Client (Flutter/Android, `client/`)

- **`kavery/integrity`** (MainActivity.kt): `checkMockLocation` (isMock /
isFromMockProvider / ALLOW_MOCK_LOCATION / AppOps OPSTR_MOCK_LOCATION),
`generateKeyAttestation` (новый EC P-256 ключ в AndroidKeyStore с
setAttestationChallenge, подпись SHA256(challenge_hex\|payload), цепочка X.509;
эмулятор/нет TEE → ошибка, без фоллбеков), `sensorsAvailable`.
- **Регистрация/скан/аттестация** начинаются с challenge: `/device/challenge`
(kind=register без JWT / kind=device_proof с JWT), `/attestations/challenge`
(user+spawn). Фоллбек-константа `dddd…` и поле `trace_incomplete` удалены.
- **Трасса**: 12–20 точек × 250 мс (окно 2.5–5 с), таймер всегда идёт; нет
GPS >1 с / более 2 точек подряд на радарном фиксе — отмена, подача не
отправляется; `trace_hash = SHA256(canonical_json(trace))` считается на
клиенте и на сервере (контрактный тест — `client/test/trace_hash_test.dart`).
- **Экран подписания**: mock/датчики-гейт → challenge → запись трассы
(«пройдите 5–10 м к осколку, не останавливайтесь») → TEE → отправка; при
отказе — причина сервера (too_far/no_movement/mock_location/…) и БЕЗ кнопки
повторной отправки (только новый challenge/сбор через радар).

### Подпись APK (pilot)

Фиксированный пилотный keystore для debug и release
(client/android/app/build.gradle.kts): SHA-256 сертификата стабилен между
сборками. Keystore хранится в репо как base64 (`client/android/pilot.p12.b64`,
пароль `kavery-pilot-2026`) и материализуется при сборке (файл pilot.p12
gенерируется и в git не попадает):

```
APK_CERT_SHA256=C52CA13B5546EEF933621D0C1A6CD53B4EEDF61531DF89A56AEF32F9AD85CB6F
```

CI (`.github/workflows/build-apk.yml`) сверяет сертификат собранного APK с
этим значением. Сервер обязан получить его в env `APK_CERT_SHA256`; без
переменной сервер отклоняет все аттестации (fail-closed).

### Переменные окружения античита

`APK_CERT_SHA256` (обязателен; иначе fail-closed), `APK_PACKAGE`
(по умолчанию `app.kavery.shards.kavery_shards`), `REQUIRE_VERIFIED_BOOT`
(true по умолчанию; false — только отладка на своём устройстве через env, не
в коде), `ATTEST_CHALLENGE_TTL` (60s), `ATTEST_TEST_ROOT_PEM` (**только
тесты/e2e**), `PLAY_INTEGRITY_PROJECT_ID` + `PLAY_INTEGRITY_SA_JSON`
(опционально).

### Проверка curl-ом (п.12.3 приёмки)

```bash
BASE=http://127.0.0.1:8080

# 1) Скан без device_proof → 403 device_proof_required (+ флаг пользователю)
curl -s -X POST $BASE/api/v1/spawns/scan \
  -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d '{"lat":55.75,"lng":37.61}'
# → {"error":"device_proof_required: …","code":"device_proof_required"}

# 2) Аттестация с trace_incomplete=true → 422 trace_incomplete_not_allowed (+ флаг)
curl -s -X POST $BASE/api/v1/attestations \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"spawn_id":"…","challenge_id":"…","trace_incomplete":true,
       "device_attestation":{…},"sensor_trace":[…],"trace_hash":"…"}'
# → {"error":"trace_incomplete_not_allowed: …","code":"trace_incomplete_not_allowed"}

# 3) Аттестация с 5 точками → 422 trace_too_short (+ флаг)
#    (sensor_trace из 5 элементов; сервер отрежет раньше — tracecheck)

# 4) Нормальная аттестация с TEE → 201 и строка payout (в тесте с мок-узлом):
#    - device/challenge → ключ AndroidKeyStore → register;
#    - device/challenge kind=device_proof → подпись → /spawns/scan (201);
#    - /attestations/challenge → трасса 20 точек → TEE → /attestations (201,
#      verified=true);
#    - payouts: SELECT status FROM payouts WHERE attestation_id='<att.id>' →
#      queued → (воркер, мок-узел) → sent.
```

Все сценарии покрыты автотестами: `go test ./...` (сценарии ТЗ п.11: 422-коды,
флаги, теневой бан, replay, foreign_spawn, mock, лимиты скана, чужие спавны,
TEE-парсер) и `flutter test` (trace_hash-контракт, TEE-канал, сбор трассы,
скан с device_proof).

### Журналы (п.7)

Логи античита пишут `reason` и **uid_hash=sha256(user_id)[:8]** (НЕ сырой
user_id), без координат и device_id — прежнее правило сохранено:
`[anticheat] flag: uid_hash=1a2b3c4d reason=mock_location flags=1`.

Отказ аттестации пишется отдельной строкой со статусом и машиночитаемым
кодом причины (полевой случай 31.12: в access-логе был виден только
«POST /attestations 422 100ms» без причины):
`[attestation] reject: status=422 code=no_movement uid_hash=1a2b3c4d ip=…: no_movement: суммарный путь 4.89 м < 2`.

---

## Что сделано (по разделам ТЗ)

| ТЗ | Реализация | Где |
|---|---|---|
| 3.1 Spawn Service | кольцо 150–500 м, OSM-фильтры, анти-кластер >200 м, nullifier-фильтр точки, скоринг (голодная/партнёрская зона, близость), топ-10, commit-reveal (seed_server/seed_server_hash/seed_final), TTL 10–15 мин, лимиты ≤3/игрок и ≤20/район·час, раскрытие seed после подписания | `server/internal/spawn/` |
| 1.2/3.1/13 PostGIS-фильтр | pg-реализация OSMSource: `ST_Contains` по `osm_pedestrian_zones` (или пешая линия ближе 15 м), `ST_Intersects` по `osm_exclusions` (вода/ж/д/трасса/стройка/промзона/частные/военные), KNN + `ST_ClosestPoint` по `osm_footways`; fail-safe: ошибка БД = «исключено»; данные — динамический osmfetch (Overpass по bbox вокруг игрока, кэш в PostGIS) | `server/internal/store/pg/osm.go`, `server/internal/osmfetch/` |
| 3.2 Attestation Service | проверки по порядку: спавн активен/TTL → timestamp → ≤30 м → device attestation → sensor_trace (≥3 точек, dist ≤ 2 м/с·dt, датчики) → nullifier (серверный: H(сид игрока‖хеш точки), PG unique + Redis TTL 24 ч) → rate limit ≤6/ч ≤30/день → anti-fraud score | `server/internal/attestation/` |
| 3.3 Auth Service | регистрация по device_id (UUID v4, валидация) + device attestation (фоллбек basic для APK вне Play), JWT access 15 мин / refresh 30 дней, повторная регистрация возвращает того же игрока | `server/internal/auth/` |
| 3.4 User Service | GET /me, PATCH /me/wallet (адрес Kavery 0x+40hex), PATCH /me/settings (200–500 м), GET /me/attestations | `server/internal/api/handlers.go` |
| 3.5 Anti-cheat | телепортация (>25 м/с), слишком гладкая траектория, нереалистичные датчики, много устройств с IP, флаги → репутация → теневой бан при ≥3 | `server/internal/anticheat/` |
| 3.6 WebSocket | WSS /ws, JWT в handshake, события spawn:new/spawn:expired/spawn:claimed/balance:update/batch:included, лимит 10 сообщ/с | `server/internal/ws/` |
| 3.7 Chain Client | REST к Kavery (два узла, переключение по правилу канона 1.5.11.12: высота → tip_hash), nonce из цепи (GET /api/nonce), self-Transfer с data, батч раз в минуту | `server/internal/chainclient/`, `server/internal/batcher/` |
| 5 Модель данных | все таблицы ТЗ + OSM-слой + индексы; mem-реализация для dev/тестов, pgx для PostgreSQL | `migrations/0001_init.sql`, `server/internal/store/` |
| 6 API | все эндпоинты ТЗ + /health + /metrics (Prometheus) | `server/internal/api/` |
| 8 Минт (Этап 1.5) | НЕ реализован (по ТЗ — после выравнивания сети) | — |
| 4 Flutter | онбординг (4 слайда: + адрес сервера), радар (CustomPainter, компас, тепло/холодно, TTL), подписание (этапы+отмена без штрафа), профиль (баланс, кооп-цель, настройки + адрес сервера, батчи цепи) | `client/lib/` |

## Проверка (все зелёные)

- `go vet ./...`, `gofmt`, **7 пакетов тестов**: контракт payload/подписи kaverytx
  (байт-в-байт с tx.rs), гео, спавн (лимиты/commit-reveal детерминизм), аттестации
  (все отказы ТЗ 3.2 по порядку), батчер (полный цикл с мок-узлом), WS (JWT, rate limit), e2e API.
- **Live-интеграция с реальным узлом Kavery 1.5.11.12** (`server/live/`):
  узел собран из исходников владельца, сервер Shards профинансирован родным
  CLI, батч из 3 аттестаций ушёл `POST /api/tx` и **включён в блок 110**
  (Меркл-корень 67b1eb6e…, tx cc92e667…, confirmations=1). Баланс self-transfer
  не изменился, nonce+1 — экономика нейтральна.

**Интеграционный тест безопасности спавна против живого PostGIS** (пункт 2 проверки): точка в воде/на трассе/в стройке → спавн отклонён; точка в парке → спавн в пешеходной зоне. Одной командой без ручной возни — `scripts/check_safety.sh` (macOS/Linux): сам поднимает PostGIS в Docker, запускает тест ВНУТРИ контейнера Go (ставить Go не нужно) и печатает итог простыми словами («парк — можно», «вода — нельзя»…). Свой район: передайте путь к `.osm.pbf`. Инструкция — README_USER.md, раздел 2.4. Ручной вариант:
```bash
docker compose up -d postgres   # PostGIS из postgis/postgis:15-3.4
KAVERY_OSM_TEST_DSN="postgres://shards:shards-dev@localhost:5432/shards" go test ./internal/store/pg/ -run TestOSMSpawnSafety -v
```

**Headless E2E-сценарий пилота** (`server/e2e/e2e_test.go`):
регистрация → WS → спавн в пешеходной зоне → аттестация (device+trace+nullifier) →
WS `balance:update` → батч → tx в блок реального узла (сверка `GET /api/tx`) →
WS `batch:included` → повторная подпись отклонена → **флаг античита `teleport`
зафиксирован в профиле** после мгновенного прыжка координат.

**Исправлено (сессия 25.12): событие `batch:included` теперь гарантируется и
сверяется.** Раньше шаг 5 принимал любой уже включённый батч (в т.ч. от прошлого
запуска) и выходил из ожидания мгновенно — на повторных прогонах событие не
попадало в 5-секундное окно («5b. ВНИМАНИЕ: batch:included не пришёл»). Это была
ошибка ТЕСТА, не WS-хаба. Теперь: шаг 3a фиксирует baseline (id последнего
батча), шаг 5 ждёт только НОВЫЙ батч (окно 90 с, `KAVERY_E2E_BATCH_WAIT`), шаг 5b
сверяет payload события с батчем шага 5 (batch_id+block_height, расхождение =
FAIL), шаг 7 детерминирован (прыжок 270–700 м при dt=1 с). Доказательство: два
запуска подряд на одном сервере — оба PASS, второй ждёт именно батч #2.

Запуск (узел + сервер с коротким интервалом батчера):
```bash
# узел Kavery 1.5.11.12 (свежая цепь, один валидатор, адрес сервера профинансирован):
kavery node --name n1 --api 127.0.0.1:17000 --p2p 127.0.0.1:17001 \
  --key <hex32> --validators self --fresh --seal-interval 8 --alloc <SERVER_ADDR>=10
# сервер (батчер каждые 15 с; спавн — вокруг GPS активных игроков):
BATCH_INTERVAL=15s SERVER_KEY_HEX=<hex32> \
JWT_SECRET=<32+> KAVERY_NODES=n1=http://127.0.0.1:17000 go run ./cmd/shards
# E2E (сервер не перезапускать между прогонами — это и есть регресс-проверка 5b):
KAVERY_E2E_SERVER=http://127.0.0.1:8080 KAVERY_E2E_WS=ws://127.0.0.1:8080/ws \
KAVERY_E2E_NODE=http://127.0.0.1:17000 go test ./e2e/ -v -count=1
```
Примечание: self-transfer сервера требует ненулевой баланс адреса — узел в
свежей цепи финансирует его через `--alloc <SERVER_ADDR>=10` (или родным
`kavery send`).

**Доказательства live-теста** (протоколы и логи — в архиве пакета MVP-1,
папка `evidence/`): полный вывод `go test ./live/ -v`, ответ реального узла
`GET /api/tx/13481dc9…` (block_height=11, confirmations=8), декодированное
data-поле с Меркл-корнем `7c3235…` (окно seq 1–3, count=3) и строки журнала
узла о скреплении блоков.

Live-тест поймал и зафиксировал **3 реальных расхождения контракта** (исправлены):
1. k256 prehashes сообщение SHA256 перед ECDSA (`recover_from_msg`, crypto.rs:64) —
   подписывать нужно SHA256(payload), не сырые байты.
2. `from` обязан быть в payload ДО подписи (иначе узел восстанавливает другой адрес).
3. Правило узла «сумма перевода должна быть больше 0» (node.rs:2363) — amount=1 нит.

Контракт адресов Go↔Rust совпал байт-в-байт (0x + SHA256(несжатый pubkey)[12..32]).

## Запуск

### Пилот на VPS (92.242.61.243) — одной командой:
```bash
sudo ./scripts/deploy_vps.sh
# соберёт server/, сгенерирует ключ, запустит systemd-юнит shards.service
# на 0.0.0.0:8080: STORE=postgres, CACHE=redis, MIGRATE=1 (PostgreSQL+PostGIS
# и Redis ставятся скриптом) — данные переживают рестарт; спавн вокруг GPS
# активных игроков, OSM — динамически через Overpass. Напечатает команду
# пополнения.
```
Правило узла «сумма > 0»: батч — самоперевод сервера на 1 нит (fee=0), поэтому
адрес сервера пополняется на ≥1 нит родным CLI узла:
```bash
cd /opt/kavery-shards && ./kavery-keygen          # 1) SERVER_KEY_HEX + SERVER_ADDR
kavery send --api http://92.242.61.243:7000 --key 1 \
  --to 0xАДРЕС_СЕРВЕРА --amount 0.001 --fee 0    # 2) +1000 нит (0.001 KERY)
sudo systemctl restart shards                     # 3) уже запущен — рестарт не обязателен
```
(--key 1 — встроенный dev-ключ узла с genesis-балансом; своим аккаунтом: `--key <hex32>`.
Перезапуск не нужен: батчер ретраит раз в минуту. Проверка баланса:
`curl http://92.242.61.243:7000/api/address/0x…`.)

### Dev без внешних сервисов (все в памяти процесса):
```bash
cd server
JWT_SECRET=$(head -c 32 /dev/urandom | base64 | tr -d '+/=')
go run ./cmd/shards   # STORE=memory CACHE=memory — динамический спавн вокруг игроков
curl localhost:8080/health
```
Спавн глобальный и динамический: осколки появляются в кольце 150–500 м вокруг
GPS активных игроков (любой город/страна); игроки одного района видят одни и
те же точки (heatmap активных в Redis, TTL 15 мин, ТЗ 5). Фиксированных
координат нет нигде — ни в конфигах, ни в коде.

### Docker Compose (PostgreSQL+PostGIS, Redis, сервер):
```bash
JWT_SECRET=… docker compose up -d
```

### Ключ сервера Shards (не валидаторский, ТЗ 11.2):
```bash
go run ./cmd/kavery-keygen            # новый ключ: SERVER_KEY_HEX + SERVER_ADDR
go run ./cmd/kavery-keygen <hex32>    # адрес по существующему seed
```

### Live-тест против узла Kavery:
```bash
# узел (из исходников владельца):
kavery node --name n1 --key 1 --validators-exact <адрес_ключа_1> --api 127.0.0.1:17000
# финансирование: kavery send --key 1 --to <SERVER_ADDR> --amount 0.001
KAVERY_LIVE_URL=http://127.0.0.1:17000 KAVERY_LIVE_KEY=<SERVER_KEY_HEX> go test ./live/ -v
```

### Динамический OSM-источник (pg-режим, ТЗ 1.2/3.1/13):
При каждом скане сервер строит bbox ВОКРУГ GPS игрока и, если район ещё не
в кэше, тянет пешую сеть/зоны/исключения из Overpass API и заливает их в
PostGIS (osm_pedestrian_zones / osm_exclusions / osm_footways / osm_fetches).
Данные живут в БД (TTL по умолчанию 7 дней) и переживают рестарт. Если OSM-
данных для точки нет (Overpass недоступен/район без пешей сети) — спавна нет
(fail-closed). Фиксированных координат нет ни в env, ни в коде.
Разовое предзаполнение района (по желанию):
```bash
DATABASE_URL=postgres://… ./scripts/osm_import.sh <lat> <lng> [radius_m]
```

### Переменные окружения сервера
`SHARDS_PORT` (8080), `STORE` (memory|postgres), `DATABASE_URL`,
`MIGRATE` (1|true — автопрогон миграций при старте), `CACHE` (memory|redis),
`REDIS_ADDR`, `JWT_SECRET` (≥32), `SERVER_KEY_HEX`,
`KAVERY_NODES` (`n1=http://…:7000,n2=http://…:7000`), `BATCH_INTERVAL` (1m),
`BATCH_MAX` (200), `REWARD_NIT` (1000000 = 1 монета), `PARTNER_MULT` (3.0),
`OVERPASS_URL` (эндпоинты Overpass через запятую; встроенный список зеркал —
по умолчанию), `OVERPASS_TTL` (168h — срок годности выгрузки в PostGIS),
`PAYOUT_KEY_HEX`, `PAYOUT_ADDR` (выплаты KERY, см. ниже),
`PAYOUT_MAX_ATTEMPTS` (5 — попыток до failed), `PAYOUT_POLL` (15s — опрос очереди).
Фиксированных гео-координат среди переменных нет и не было в проде:
спавн всегда вокруг GPS каждого активного игрока.

### Выплаты KERY игрокам (без правок ядра Kavery)
После ПРИНЯТОЙ аттестации (после начисления баланса в PostgreSQL) создаётся
запись в таблице `payouts` на сумму начисленной награды; serialized воркер
переводит KERY с выплатного адреса на `users.kavery_address` обычным
Transfer'ом с fee=0 и пустым data (тот же контур, что у батчей: nonce из
GET /api/nonce/:addr, POST /api/tx, включение по GET /api/tx/:id — достаточно
одного узла n1, который формирует блоки; кворум/пиры не нужны).

Настройка (ключ ОТДЕЛЬНЫЙ от батчей, SERVER_KEY_HEX остаётся только для них):
```bash
go run ./cmd/kavery-keygen payout     # → PAYOUT_KEY_HEX + PAYOUT_ADDR
# PAYOUT_ADDR пополняется владельцем (перевод с @nikura); пополнение/свип — на стороне владельца.
PAYOUT_KEY_HEX=<hex32> PAYOUT_ADDR=0x… KAVERY_NODES=n1=http://…:7000 …
```
- Не задан `PAYOUT_KEY_HEX` (или узлов нет) → выплаты выключены (graceful
  skip), батчи работают как раньше. `PAYOUT_ADDR` сверяется с адресом ключа
  (адрес отправителя определяет ключ); при расхождении выплаты отключаются
  с предупреждением в логе.
- Адреса у игрока нет → payout в статусе `pending_address`; при появлении/
  смене адреса (`PATCH /api/v1/me/wallet`) все его `pending_address`
  переходят в `queued`. Адрес есть → сразу `queued`.
- Воркер — одна сериализованная очередь, одна tx за раз; queued-выплаты
  одного игрока на один адрес агрегируются в один перевод (сумма).
- `tx_hash` сохраняется сразу после приёма tx узлом (до включения в блок):
  после рестарта воркер сначала проверяет статус сохранённой tx — двойная
  выплата исключена.
- Узел недоступен → payout остаётся в `queued`, попытка не сжигается, батчи
  продолжают работать. Ошибка отправки/таймаут включения → attempts+1,
  ретрай с backoff; после `PAYOUT_MAX_ATTEMPTS` → `failed` + лог.

Проверка на проде:
```sql
SELECT id, user_id, address, amount_nit, status, tx_hash, block_height,
       attempts, error, created_at, sent_at
FROM payouts ORDER BY id DESC LIMIT 10;
SELECT status, count(*), sum(amount_nit) FROM payouts GROUP BY status;
```
До/после: `GET /api/nonce/:PAYOUT_ADDR` и высота `GET /api/stats` узла n1 —
после выплаты nonce растёт ровно на число включённых переводов, tx видна в
`GET /api/tx/:tx_hash` с `block_height`.

### Flutter-клиент
`client/` — lib/ + pubspec + Android-обёртки (Gradle с ограничением -Xmx1G).
**Адрес сервера вводится в приложении**: онбординг (слайд «Сервер») и
Профиль → Настройки → «Сервер Shards»; хранится во flutter_secure_storage
(`shards.server_url`), REST и WS ходят на него. WS-адрес вычисляется
автоматически (http→ws, https→wss, + /ws). Приоритет источника:
secure_storage → `--dart-define=SHARDS_URL` (fallback сборки) → дефолт
`http://92.242.61.243:8080`. Смена адреса пересоздаёт сессию без
переустановки (RestartWidget в main.dart). Сборка APK:
```bash
cd client && flutter pub get
flutter build apk --release --target-platform android-arm64   # подпись debug-ключом — для пилота
# fallback-адрес при сборке (не обязателен):
# --dart-define=SHARDS_URL=http://IP:8080
```
Готовые пути сборки для владельца: **README_USER.md** (разделы 1–2):
- GitHub Actions (`.github/workflows/build-apk.yml`): собирает APK прямо из
  `client/` репозитория при пуше в main и по Run workflow (zip-архивы больше
  не используются); APK + sha256 — в артефактах запуска;
- локально: `scripts/build_apk.sh` (macOS/Linux) / `scripts/build_apk.bat`
  (Windows) на машине с Flutter+Android SDK.

AndroidManifest (`client/android/app/src/main/AndroidManifest.xml`):
`INTERNET`, `ACCESS_FINE_LOCATION`, `ACCESS_COARSE_LOCATION`,
`android:usesCleartextTraffic="true"` (пилот идёт по http на голый IP;
при переезде на https+домен вернуть false). CI проверяет эти строки
grep-шагом ДО сборки.

Компас работает БЕЗ flutter_compass/NDK и без новых плагинов: MainActivity
через EventChannel «kavery/orientation» стримит нативный TYPE_ROTATION_VECTOR
(fused-сенсор, tilt-компенсация внутри, проверка accuracy),
`lib/services/compass_service.dart` строит матрицу ровно как
SensorManager.getRotationMatrixFromVector (AOSP) и считает азимут
atan2(R[1], R[4]); fallback — магнитометр+акселерометр (та же AOSP-математика);
круговая EMA, guard скачков, при недоступном/неточном компасе радар уходит в
north-up с предупреждением. Пакет `path_provider_android` запинен на 2.2.10
(dependency_overrides) — версии 2.3+ тянут jni/CMake/NDK, которые не нужны.
Push (FCM/APNs) — закомментированы в pubspec до google-services.json (ТЗ 4.2);
MVP-1 доставляет события через WS.

## Чего НЕТ (честно, по ТЗ 10)

- Этап 1.5 (минт, TxKind::Reward) — после выравнивания сети n1/n2 (ТЗ 8).
- Плей-интегрити серверная верификация (Integrity Verdict API) — заглушка basic.
- Динамический OSM-флоу (Overpass → PostGIS) прогнан на тестовых точках
  нескольких городов через e2e; предзаполнение района — `scripts/osm_import.sh`
  (его прогон на РЕАЛЬНОМ городе — на инфраструктуре владельца, нужен живой
  PostGIS).
- iOS-обёртка (Android-обёртки сгенерированы, APK собирается), FCM/APNs,
  Prometheus/Grafana/Sentry (Этап 4).

## Ответы на открытые вопросы ТЗ (раздел 11)

1. **Go или Node.js** — Go: сервер собран и протестирован на Go 1.22 (stdlib-роутер,
   нулевые внешние HTTP-фреймворки; зависимости только pgx/go-redis/gorilla/jwt/secp256k1).
2. **Ключ сервера** — отдельный адрес, НЕ валидаторский: подтверждено live-тестом
   (адрес сервера 0xb84c… получил 1000 нит от пропозера, батч ушёл с него же).
   `cmd/kavery-keygen` генерирует/показывает пару SERVER_KEY_HEX/SERVER_ADDR.
3. **Район пилота** — решение владельца; критерий — полнота OSM в регионе
   (скрипт scripts/osm_import.sh показывает счётчик зон/путей по городу).
4. **Партнёр НКО** — вне технической части; зоны с reward_multiplier уже в модели (zones).
5. **Правка ядра для минта после выравнивания сети** — подтверждено; до того
   MVP-1 работает полностью без правок ядра (проверено live).

## Структура
```
kavery-shards (репозиторий, ветка main)
├── README.md                 ← этот файл
├── README_USER.md            ← «Запуск за 5 шагов» + инструкции владельца
├── .github/workflows/        ← CI: go vet/test + сборка APK из client/
│                               (артефакты: kavery-shards-apk + kavery-shards-src)
├── docker-compose.yml        ← PostGIS + Redis + сервер (прод)
├── migrations/0001_init.sql  ← схема ТЗ 5
├── scripts/
│   ├── deploy_vps.sh         ← развёртывание сервера на VPS (systemd, 0.0.0.0:8080)
│   ├── build_apk.sh/.bat     ← локальная сборка APK
│   └── check_safety.sh       ← проверка OSM-правил одним запуском (Docker)
│       (прод-пайплайн OSM, Windows-скрипты и setup_mobile_toolchain — в архиве MVP-1)
├── server/                   ← Go 1.22 (cmd/shards, cmd/kavery-keygen, internal/*, live/, e2e/)
└── client/                   ← Flutter (lib/, pubspec.yaml, android/)
```

> Файлы, не влияющие на сборку/проверки (ТЗ-документы в `docs/`, протоколы
> тестов в `evidence/`, прод-скрипты OSM, pubspec.lock, gradle-wrapper.jar —
> регенерируется в CI), лежат в архиве пакета MVP-1 и добавляются в репо по
> мере необходимости.
