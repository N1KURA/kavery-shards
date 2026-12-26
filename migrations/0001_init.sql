-- Kavery Shards MVP-1 — схема PostgreSQL 15+ / PostGIS (ТЗ v1.1, раздел 5).
-- Применение: psql "$DATABASE_URL" -f migrations/0001_init.sql
-- (сервер Shards с MIGRATE=true создаёт её сам при старте).

CREATE EXTENSION IF NOT EXISTS postgis;

-- Игроки: никаких PII — только device_id (UUID v4 из secure storage, ТЗ 3.3).
CREATE TABLE IF NOT EXISTS users (
    id             UUID PRIMARY KEY,
    device_id      UUID UNIQUE NOT NULL,
    balance        BIGINT      NOT NULL DEFAULT 0,          -- нит монеты Shards (1 монета = 1e6)
    reputation     INT         NOT NULL DEFAULT 100,
    flags          TEXT[]      NOT NULL DEFAULT '{}',       -- анти-фрод флаги (ТЗ 3.5)
    shadow_ban     BOOLEAN     NOT NULL DEFAULT FALSE,      -- ≥3 флагов (ТЗ 3.5)
    created_at     TIMESTAMPTZ NOT NULL DEFAULT now(),
    radar_radius_m INT         NOT NULL DEFAULT 300,        -- 200–500 м (ТЗ 3.4)
    kavery_address TEXT        NOT NULL DEFAULT ''          -- адрес кошелька Kavery (0x + 40 hex; приватный ключ не хранится)
);
-- Для БД, поднятых до появления кошелька:
ALTER TABLE users ADD COLUMN IF NOT EXISTS kavery_address TEXT NOT NULL DEFAULT '';

-- Осколки (спавны). Точка — PostGIS (индекс по активным).
CREATE TABLE IF NOT EXISTS spawns (
    id               UUID PRIMARY KEY,
    point            GEOMETRY(Point, 4326) NOT NULL,
    osm_zone_id      TEXT        NOT NULL,
    seed_server_hash TEXT        NOT NULL,                 -- публичный лог (ТЗ 3.1 п.5)
    seed_server      TEXT,                                 -- раскрывается после подписания
    seed_final       TEXT        NOT NULL,                 -- SHA256(seed_server + seed_player)
    expires_at       TIMESTAMPTZ NOT NULL,                 -- TTL 10–15 мин
    nullifier        TEXT,
    status           TEXT        NOT NULL DEFAULT 'active',-- active|claimed|expired
    created_by       UUID        NOT NULL,                 -- для кого спавн (лимит ≤3, ТЗ 3.1)
    claimed_by       UUID,
    reward           BIGINT      NOT NULL,                 -- фиксированная награда (ТЗ 1.2)
    partner          BOOLEAN     NOT NULL DEFAULT FALSE,   -- закрытая зона (ТЗ 1.3)
    district         TEXT        NOT NULL,                 -- лимит ≤20 спавнов/час (ТЗ 3.1)
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS spawns_active_gix ON spawns USING GIST (point) WHERE status = 'active';
CREATE INDEX IF NOT EXISTS spawns_district_idx ON spawns (district, created_at);
CREATE INDEX IF NOT EXISTS spawns_created_by_idx ON spawns (created_by, status);

-- Аттестации. Координаты хранятся ≤24 ч (ТЗ 7): чистит cron (см. README).
CREATE TABLE IF NOT EXISTS attestations (
    id                 UUID PRIMARY KEY,
    spawn_id           UUID        NOT NULL REFERENCES spawns(id),
    user_id            UUID        NOT NULL REFERENCES users(id),
    point              GEOMETRY(Point, 4326) NOT NULL,
    ts                 TIMESTAMPTZ NOT NULL,
    device_attestation TEXT        NOT NULL,
    sensor_trace       JSONB       NOT NULL,               -- трасса ≤7 дней (ТЗ 7)
    nullifier          TEXT        NOT NULL,               -- H(сид игрока ‖ хеш точки)
    status             TEXT        NOT NULL DEFAULT 'pending', -- pending|batched|rejected
    batch_id           BIGINT,
    reject_reason      TEXT,
    ip                 INET,
    created_at         TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS attestations_status_idx ON attestations (status, created_at);
CREATE INDEX IF NOT EXISTS attestations_user_idx ON attestations (user_id, created_at DESC);

-- Nullifier-реестр: одна точка — одна аттестация на игрока (ТЗ 5).
CREATE TABLE IF NOT EXISTS nullifiers (
    nullifier  TEXT PRIMARY KEY,
    user_id    UUID        NOT NULL,
    point_hash TEXT        NOT NULL,
    used_at    TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- Батчи фиксации (ТЗ 3.7 и 8): Меркл-корень пачки → self-Transfer в Kavery.
CREATE TABLE IF NOT EXISTS batches (
    id                BIGSERIAL PRIMARY KEY,
    merkle_root       TEXT        NOT NULL,
    tx_hash           TEXT        NOT NULL DEFAULT '',    -- id транзакции Kavery
    tx_id             TEXT        NOT NULL DEFAULT '',
    included_at       TIMESTAMPTZ,
    block_height      BIGINT      NOT NULL DEFAULT 0,
    attestations_count INT        NOT NULL,
    seq_from          BIGINT      NOT NULL,
    seq_to            BIGINT      NOT NULL
);

-- Закрытые зоны партнёров (ТЗ 5): polygon, множитель награды, окно активности.
CREATE TABLE IF NOT EXISTS zones (
    id                TEXT PRIMARY KEY,
    name              TEXT        NOT NULL,
    polygon           JSONB       NOT NULL,               -- [[lat,lng],…] или GeoJSON
    reward_multiplier DOUBLE PRECISION NOT NULL DEFAULT 1.0,
    active_from       TIMESTAMPTZ NOT NULL DEFAULT now(),
    active_to         TIMESTAMPTZ NOT NULL DEFAULT 'infinity'
);

-- Rate limit (ТЗ 3.2 п.7): ≤6/час, ≤30/день; дублирует Redis-счётчики.
-- «window» — зарезервированное слово PostgreSQL: только в кавычках.
CREATE TABLE IF NOT EXISTS rate_limits (
    user_id    UUID NOT NULL,
    "window"   TEXT NOT NULL,                              -- 'hour:2026122513' | 'day:20261225'
    count      INT  NOT NULL DEFAULT 0,
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, "window")
);

-- ══ OSM-слой (ТЗ 5): заполняется динамическим osmfetch (Overpass по bbox
-- вокруг GPS игрока) либо разово scripts/osm_import.sh ══

CREATE TABLE IF NOT EXISTS osm_pedestrian_zones (
    osm_zone_id TEXT PRIMARY KEY,
    geom        GEOMETRY(Geometry, 4326) NOT NULL,        -- пешеходные зоны (парки, площади, пешеходные улицы)
    lit         BOOLEAN DEFAULT NULL                      -- osm lit=yes (ночной режим, ТЗ 4.3)
);
CREATE INDEX IF NOT EXISTS osm_ped_gix ON osm_pedestrian_zones USING GIST (geom);

CREATE TABLE IF NOT EXISTS osm_exclusions (
    osm_zone_id TEXT PRIMARY KEY,
    geom        GEOMETRY(Geometry, 4326) NOT NULL,
    kind        TEXT NOT NULL                             -- water|railway|motorway|construction|industrial|private|military|cliff
);
CREATE INDEX IF NOT EXISTS osm_excl_gix ON osm_exclusions USING GIST (geom);

CREATE TABLE IF NOT EXISTS osm_footways (
    way_id BIGINT PRIMARY KEY,
    geom   GEOMETRY(LineString, 4326) NOT NULL            -- достижимость (ТЗ 3.1 п.2)
);
CREATE INDEX IF NOT EXISTS osm_foot_gix ON osm_footways USING GIST (geom);

-- Отметки динамической выгрузки OSM (osmfetch): bbox строится вокруг GPS
-- игрока, фиксированных координат нет; TTL проверяется по fetched_at.
CREATE TABLE IF NOT EXISTS osm_fetches (
    id         BIGSERIAL PRIMARY KEY,
    center     GEOMETRY(Point, 4326) NOT NULL,
    radius_m   INT NOT NULL,
    fetched_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS osm_fetches_gix ON osm_fetches USING GIST (center);
