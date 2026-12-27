// Package pg — реализация store.Store поверх PostgreSQL 15+ / PostGIS.
// Схема — migrations/0001_init.sql (ТЗ v1.1, раздел 5).
package pg

import (
        "context"
        "errors"
        "fmt"
        "time"

        "github.com/jackc/pgx/v5"
        "github.com/jackc/pgx/v5/pgxpool"

        "shards/internal/model"
        "shards/internal/store"
)

// Store — pgx-пул + Store.
type Store struct {
        pool *pgxpool.Pool
        ctx  context.Context
}

// Open — подключение по DSN (DATABASE_URL) и прогон миграции при needMigrate.
func Open(dsn string, needMigrate bool) (*Store, error) {
        cfg, err := pgxpool.ParseConfig(dsn)
        if err != nil {
                return nil, err
        }
        cfg.MaxConns = 8
        pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
        if err != nil {
                return nil, err
        }
        s := &Store{pool: pool, ctx: context.Background()}
        if err := pool.Ping(s.ctx); err != nil {
                return nil, err
        }
        if needMigrate {
                if err := s.Migrate(); err != nil {
                        return nil, fmt.Errorf("миграция: %w", err)
                }
        }
        return s, nil
}

func (s *Store) Close() error { s.pool.Close(); return nil }

// Pool — доступ к pgx-пулу для служебных слоёв (osmfetch: кэш OSM-выгрузок).
func (s *Store) Pool() *pgxpool.Pool { return s.pool }

// Migrate — схема MVP-1 идентична migrations/0001_init.sql (минимальный набор
// для поднятия «с нуля» без psql; PostGIS-расширение должно быть установлено).
func (s *Store) Migrate() error {
        stmts := []string{
                `CREATE EXTENSION IF NOT EXISTS postgis`,
                `CREATE TABLE IF NOT EXISTS users (
                        id UUID PRIMARY KEY,
                        device_id UUID UNIQUE NOT NULL,
                        balance BIGINT NOT NULL DEFAULT 0,
                        reputation INT NOT NULL DEFAULT 100,
                        flags TEXT[] NOT NULL DEFAULT '{}',
                        shadow_ban BOOLEAN NOT NULL DEFAULT FALSE,
                        created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                        radar_radius_m INT NOT NULL DEFAULT 300)`,
                // Для БД, поднятых до MVP-1.3: адрес кошелька Kavery (0x + 40 hex).
                `ALTER TABLE users ADD COLUMN IF NOT EXISTS kavery_address TEXT NOT NULL DEFAULT ''`,
                `CREATE TABLE IF NOT EXISTS spawns (
                        id UUID PRIMARY KEY,
                        point GEOMETRY(Point, 4326) NOT NULL,
                        osm_zone_id TEXT NOT NULL,
                        seed_server_hash TEXT NOT NULL,
                        seed_server TEXT,
                        seed_final TEXT NOT NULL,
                        expires_at TIMESTAMPTZ NOT NULL,
                        nullifier TEXT,
                        status TEXT NOT NULL DEFAULT 'active',
                        created_by UUID NOT NULL,
                        claimed_by UUID,
                        reward BIGINT NOT NULL,
                        partner BOOLEAN NOT NULL DEFAULT FALSE,
                        district TEXT NOT NULL,
                        created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
                `CREATE INDEX IF NOT EXISTS spawns_active_gix ON spawns
                        USING GIST (point) WHERE status = 'active'`,
                `CREATE TABLE IF NOT EXISTS attestations (
                        id UUID PRIMARY KEY,
                        spawn_id UUID NOT NULL REFERENCES spawns(id),
                        user_id UUID NOT NULL REFERENCES users(id),
                        point GEOMETRY(Point, 4326) NOT NULL,
                        ts TIMESTAMPTZ NOT NULL,
                        device_attestation TEXT NOT NULL,
                        sensor_trace JSONB NOT NULL,
                        nullifier TEXT NOT NULL,
                        status TEXT NOT NULL DEFAULT 'pending',
                        batch_id BIGINT,
                        reject_reason TEXT,
                        ip INET,
                        created_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
                `CREATE INDEX IF NOT EXISTS attestations_status_idx ON attestations (status)`,
                `CREATE TABLE IF NOT EXISTS nullifiers (
                        nullifier TEXT PRIMARY KEY,
                        user_id UUID NOT NULL,
                        point_hash TEXT NOT NULL,
                        used_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
                `CREATE TABLE IF NOT EXISTS batches (
                        id BIGSERIAL PRIMARY KEY,
                        merkle_root TEXT NOT NULL,
                        tx_hash TEXT NOT NULL DEFAULT '',
                        tx_id TEXT NOT NULL DEFAULT '',
                        included_at TIMESTAMPTZ,
                        block_height BIGINT NOT NULL DEFAULT 0,
                        attestations_count INT NOT NULL,
                        seq_from BIGINT NOT NULL,
                        seq_to BIGINT NOT NULL)`,
                `CREATE TABLE IF NOT EXISTS zones (
                        id TEXT PRIMARY KEY,
                        name TEXT NOT NULL,
                        polygon JSONB NOT NULL,
                        reward_multiplier DOUBLE PRECISION NOT NULL DEFAULT 1.0,
                        active_from TIMESTAMPTZ NOT NULL DEFAULT now(),
                        active_to TIMESTAMPTZ NOT NULL DEFAULT 'infinity')`,
                `CREATE TABLE IF NOT EXISTS rate_limits (
                        user_id UUID NOT NULL,
                        "window" TEXT NOT NULL,
                        count INT NOT NULL DEFAULT 0,
                        updated_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                        PRIMARY KEY (user_id, "window"))`,
                // OSM-слой (ТЗ 5): пустые таблицы — валидное состояние (ТЗ 13:
                // нет данных для точки — нет спавна). Заполнение — динамический
                // osmfetch (Overpass по bbox вокруг игрока) либо osm_import.sh.
                `CREATE TABLE IF NOT EXISTS osm_pedestrian_zones (
                        osm_zone_id TEXT PRIMARY KEY,
                        geom GEOMETRY(Geometry, 4326) NOT NULL,
                        lit BOOLEAN DEFAULT NULL)`,
                `CREATE INDEX IF NOT EXISTS osm_ped_gix ON osm_pedestrian_zones USING GIST (geom)`,
                `CREATE TABLE IF NOT EXISTS osm_exclusions (
                        osm_zone_id TEXT PRIMARY KEY,
                        geom GEOMETRY(Geometry, 4326) NOT NULL,
                        kind TEXT NOT NULL)`,
                `CREATE INDEX IF NOT EXISTS osm_excl_gix ON osm_exclusions USING GIST (geom)`,
                `CREATE TABLE IF NOT EXISTS osm_footways (
                        way_id BIGINT PRIMARY KEY,
                        geom GEOMETRY(LineString, 4326) NOT NULL)`,
                `CREATE INDEX IF NOT EXISTS osm_foot_gix ON osm_footways USING GIST (geom)`,
                // Динамическая выгрузка OSM (osmfetch): отметки «вокруг точки
                // выгружены свежие данные». Bbox всегда строится вокруг GPS
                // игрока — фиксированных координат нет.
                `CREATE TABLE IF NOT EXISTS osm_fetches (
                        id BIGSERIAL PRIMARY KEY,
                        center GEOMETRY(Point, 4326) NOT NULL,
                        radius_m INT NOT NULL,
                        fetched_at TIMESTAMPTZ NOT NULL DEFAULT now())`,
                `CREATE INDEX IF NOT EXISTS osm_fetches_gix ON osm_fetches USING GIST (center)`,
                // Выплаты KERY игрокам (PAYOUT_KEY_HEX/PAYOUT_ADDR): зеркало
                // награды в цепи. Индексы — по user_id (профиль) и status (очередь).
                `CREATE TABLE IF NOT EXISTS payouts (
                        id BIGSERIAL PRIMARY KEY,
                        user_id UUID NOT NULL,
                        address TEXT NOT NULL DEFAULT '',
                        amount_nit BIGINT NOT NULL,
                        status TEXT NOT NULL DEFAULT 'pending_address',
                        tx_hash TEXT NOT NULL DEFAULT '',
                        block_height BIGINT NOT NULL DEFAULT 0,
                        attempts INT NOT NULL DEFAULT 0,
                        error TEXT NOT NULL DEFAULT '',
                        created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
                        sent_at TIMESTAMPTZ)`,
                `CREATE INDEX IF NOT EXISTS payouts_user_idx ON payouts (user_id, created_at)`,
                `CREATE INDEX IF NOT EXISTS payouts_status_idx ON payouts (status, id)`,
        }
        for _, q := range stmts {
                if _, err := s.pool.Exec(s.ctx, q); err != nil {
                        return fmt.Errorf("%s: %w", firstWords(q), err)
                }
        }
        return nil
}

func firstWords(q string) string {
        r := []rune(q)
        n := len(r)
        if n > 60 {
                n = 60
        }
        return string(r[:n])
}

// ── Users ──

func (s *Store) CreateUser(u *model.User) error {
        flags := u.Flags
        if flags == nil {
                flags = []string{} // защита от NULL: колонка NOT NULL DEFAULT '{}'
        }
        _, err := s.pool.Exec(s.ctx,
                `INSERT INTO users (id, device_id, balance, reputation, flags, shadow_ban, created_at, radar_radius_m, kavery_address)
                 VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
                u.ID, u.DeviceID, u.Balance, u.Reputation, flags, u.ShadowBan, u.CreatedAt, u.Settings.RadarRadiusM, u.KaveryAddress)
        return mapErr(err)
}

func (s *Store) UserByID(id string) (*model.User, error) {
        return s.scanUser(s.pool.QueryRow(s.ctx,
                `SELECT id, device_id::text, balance, reputation, flags, shadow_ban, created_at, radar_radius_m, kavery_address
                 FROM users WHERE id = $1`, id))
}

func (s *Store) UserByDevice(deviceID string) (*model.User, error) {
        return s.scanUser(s.pool.QueryRow(s.ctx,
                `SELECT id, device_id::text, balance, reputation, flags, shadow_ban, created_at, radar_radius_m, kavery_address
                 FROM users WHERE device_id = $1`, deviceID))
}

func (s *Store) UpdateUser(u *model.User) error {
        flags := u.Flags
        if flags == nil {
                flags = []string{} // защита от NULL (колонка NOT NULL)
        }
        ct, err := s.pool.Exec(s.ctx,
                `UPDATE users SET balance=$2, reputation=$3, flags=$4, shadow_ban=$5, radar_radius_m=$6, kavery_address=$7 WHERE id=$1`,
                u.ID, u.Balance, u.Reputation, flags, u.ShadowBan, u.Settings.RadarRadiusM, u.KaveryAddress)
        if err != nil {
                return err
        }
        if ct.RowsAffected() == 0 {
                return store.ErrNotFound
        }
        return nil
}

func (s *Store) scanUser(row pgx.Row) (*model.User, error) {
        var u model.User
        var created time.Time
        err := row.Scan(&u.ID, &u.DeviceID, &u.Balance, &u.Reputation, &u.Flags, &u.ShadowBan, &created, &u.Settings.RadarRadiusM, &u.KaveryAddress)
        if errors.Is(err, pgx.ErrNoRows) {
                return nil, store.ErrNotFound
        }
        if err != nil {
                return nil, err
        }
        u.CreatedAt = created
        return &u, nil
}

// ── Spawns ──

func (s *Store) CreateSpawn(sp *model.Spawn) error {
        _, err := s.pool.Exec(s.ctx,
                `INSERT INTO spawns (id, point, osm_zone_id, seed_server_hash, seed_final,
                        expires_at, nullifier, status, created_by, claimed_by, reward, partner, district, created_at)
                 VALUES ($1, ST_SetSRID(ST_MakePoint($2,$3),4326), $4,$5,$6,$7,$8,$9,$10,NULLIF($11,'')::uuid,$12,$13,$14,$15)`,
                sp.ID, sp.Point.Lng, sp.Point.Lat, sp.ZoneID, sp.SeedServerHash, sp.SeedFinal,
                sp.ExpiresAt, sp.Nullifier, sp.Status, sp.CreatedBy, sp.ClaimedBy, sp.Reward, sp.Partner, sp.District, sp.CreatedAt)
        return mapErr(err)
}

func (s *Store) SpawnByID(id string) (*model.Spawn, error) {
        return s.scanSpawn(s.pool.QueryRow(s.ctx,
                `SELECT id, ST_Y(point::geometry), ST_X(point::geometry), osm_zone_id, seed_server_hash,
                        COALESCE(seed_server,''), seed_final, expires_at, COALESCE(nullifier,''), status,
                        COALESCE(created_by::text,''), COALESCE(claimed_by::text,''), reward, partner, district, created_at
                 FROM spawns WHERE id=$1`, id))
}

func (s *Store) UpdateSpawn(sp *model.Spawn) error {
        ct, err := s.pool.Exec(s.ctx,
                `UPDATE spawns SET status=$2, claimed_by=NULLIF($3,'')::uuid, seed_server=NULLIF($4,''),
                 nullifier=NULLIF($5,''), expires_at=$6 WHERE id=$1`,
                sp.ID, sp.Status, sp.ClaimedBy, sp.SeedServer, sp.Nullifier, sp.ExpiresAt)
        if err != nil {
                return err
        }
        if ct.RowsAffected() == 0 {
                return store.ErrNotFound
        }
        return nil
}

func (s *Store) ActiveSpawnsInRadius(p model.GeoPoint, radiusM float64) ([]*model.Spawn, error) {
        rows, err := s.pool.Query(s.ctx,
                `SELECT id, ST_Y(point::geometry), ST_X(point::geometry), osm_zone_id, seed_server_hash,
                        COALESCE(seed_server,''), seed_final, expires_at, COALESCE(nullifier,''), status,
                        COALESCE(created_by::text,''), COALESCE(claimed_by::text,''), reward, partner, district, created_at
                 FROM spawns
                 WHERE status='active' AND ST_DWithin(point, ST_SetSRID(ST_MakePoint($1,$2),4326)::geography, $3)
                 ORDER BY created_at DESC`,
                p.Lng, p.Lat, radiusM)
        if err != nil {
                return nil, err
        }
        return s.collectSpawns(rows)
}

func (s *Store) ActiveSpawnsByUser(userID string) ([]*model.Spawn, error) {
        rows, err := s.pool.Query(s.ctx,
                `SELECT id, ST_Y(point::geometry), ST_X(point::geometry), osm_zone_id, seed_server_hash,
                        COALESCE(seed_server,''), seed_final, expires_at, COALESCE(nullifier,''), status,
                        COALESCE(created_by::text,''), COALESCE(claimed_by::text,''), reward, partner, district, created_at
                 FROM spawns WHERE status='active' AND created_by=$1`, userID)
        if err != nil {
                return nil, err
        }
        return s.collectSpawns(rows)
}

func (s *Store) CountSpawnsSince(district string, since time.Time) (int, error) {
        var n int
        err := s.pool.QueryRow(s.ctx,
                `SELECT count(*) FROM spawns WHERE district=$1 AND created_at > $2`, district, since).Scan(&n)
        return n, err
}

func (s *Store) ExpireStaleSpawns(now time.Time) (int, error) {
        ct, err := s.pool.Exec(s.ctx,
                `UPDATE spawns SET status='expired' WHERE status='active' AND expires_at < $1`, now)
        return int(ct.RowsAffected()), err
}

func (s *Store) scanSpawn(row pgx.Row) (*model.Spawn, error) {
        var sp model.Spawn
        var created time.Time
        err := row.Scan(&sp.ID, &sp.Point.Lat, &sp.Point.Lng, &sp.ZoneID, &sp.SeedServerHash,
                &sp.SeedServer, &sp.SeedFinal, &sp.ExpiresAt, &sp.Nullifier, &sp.Status,
                &sp.CreatedBy, &sp.ClaimedBy, &sp.Reward, &sp.Partner, &sp.District, &created)
        if errors.Is(err, pgx.ErrNoRows) {
                return nil, store.ErrNotFound
        }
        if err != nil {
                return nil, err
        }
        sp.CreatedAt = created
        return &sp, nil
}

func (s *Store) collectSpawns(rows pgx.Rows) ([]*model.Spawn, error) {
        defer rows.Close()
        var out []*model.Spawn
        for rows.Next() {
                sp, err := s.scanSpawn(rows)
                if err != nil {
                        return nil, err
                }
                out = append(out, sp)
        }
        return out, rows.Err()
}

// ── Zones ──

func (s *Store) Zones() ([]*model.Zone, error) {
        rows, err := s.pool.Query(s.ctx,
                `SELECT id, name, polygon::text, reward_multiplier, active_from, active_to FROM zones`)
        if err != nil {
                return nil, err
        }
        defer rows.Close()
        var out []*model.Zone
        for rows.Next() {
                var z model.Zone
                var polyJSON string
                if err := rows.Scan(&z.ID, &z.Name, &polyJSON, &z.RewardMultiplier, &z.ActiveFrom, &z.ActiveTo); err != nil {
                        return nil, err
                }
                if err := unmarshalPolygon(polyJSON, &z.Polygon); err != nil {
                        return nil, err
                }
                out = append(out, &z)
        }
        return out, rows.Err()
}

// ── Attestations ──

func (s *Store) CreateAttestation(a *model.Attestation) error {
        trace, err := marshalTrace(a.SensorTrace)
        if err != nil {
                return err
        }
        _, err = s.pool.Exec(s.ctx,
                `INSERT INTO attestations (id, spawn_id, user_id, point, ts, device_attestation,
                 sensor_trace, nullifier, status, reject_reason, ip, created_at)
                 VALUES ($1,$2,$3, ST_SetSRID(ST_MakePoint($4,$5),4326), $6,$7,$8::jsonb,$9,$10,NULLIF($11,''),NULLIF($12,'')::inet,$13)`,
                a.ID, a.SpawnID, a.UserID, a.Point.Lng, a.Point.Lat, a.Timestamp,
                a.DeviceAttestation, trace, a.Nullifier, a.Status, a.RejectReason, a.IP, a.CreatedAt)
        return mapErr(err)
}

func (s *Store) AttestationByID(id string) (*model.Attestation, error) {
        return s.scanAttestation(s.pool.QueryRow(s.ctx,
                `SELECT id, spawn_id::text, user_id::text, ST_Y(point::geometry), ST_X(point::geometry),
                 ts, device_attestation, sensor_trace::text, nullifier, status, COALESCE(batch_id,0),
                 COALESCE(reject_reason,''), ip::text, created_at
                 FROM attestations WHERE id=$1`, id))
}

func (s *Store) AttestationsByUser(userID string, limit, offset int) ([]*model.Attestation, error) {
        rows, err := s.pool.Query(s.ctx,
                `SELECT id, spawn_id::text, user_id::text, ST_Y(point::geometry), ST_X(point::geometry),
                 ts, device_attestation, sensor_trace::text, nullifier, status, COALESCE(batch_id,0),
                 COALESCE(reject_reason,''), ip::text, created_at
                 FROM attestations WHERE user_id=$1 ORDER BY created_at DESC LIMIT $2 OFFSET $3`,
                userID, limit, offset)
        if err != nil {
                return nil, err
        }
        defer rows.Close()
        var out []*model.Attestation
        for rows.Next() {
                a, err := s.scanAttestation(rows)
                if err != nil {
                        return nil, err
                }
                out = append(out, a)
        }
        return out, rows.Err()
}

func (s *Store) PendingAttestations(limit int) ([]*model.Attestation, error) {
        rows, err := s.pool.Query(s.ctx,
                `SELECT id, spawn_id::text, user_id::text, ST_Y(point::geometry), ST_X(point::geometry),
                 ts, device_attestation, sensor_trace::text, nullifier, status, COALESCE(batch_id,0),
                 COALESCE(reject_reason,''), ip::text, created_at
                 FROM attestations WHERE status='pending' ORDER BY created_at LIMIT $1`, limit)
        if err != nil {
                return nil, err
        }
        defer rows.Close()
        var out []*model.Attestation
        for rows.Next() {
                a, err := s.scanAttestation(rows)
                if err != nil {
                        return nil, err
                }
                out = append(out, a)
        }
        return out, rows.Err()
}

func (s *Store) MarkAttestationsBatched(ids []string, batchID int64) error {
        tx, err := s.pool.Begin(s.ctx)
        if err != nil {
                return err
        }
        defer tx.Rollback(s.ctx)
        for _, id := range ids {
                if _, err := tx.Exec(s.ctx,
                        `UPDATE attestations SET status='batched', batch_id=$2 WHERE id=$1`, id, batchID); err != nil {
                        return err
                }
        }
        return tx.Commit(s.ctx)
}

func (s *Store) LastAttestationByUser(userID string) (*model.Attestation, error) {
        return s.scanAttestation(s.pool.QueryRow(s.ctx,
                `SELECT id, spawn_id::text, user_id::text, ST_Y(point::geometry), ST_X(point::geometry),
                 ts, device_attestation, sensor_trace::text, nullifier, status, COALESCE(batch_id,0),
                 COALESCE(reject_reason,''), ip::text, created_at
                 FROM attestations WHERE user_id=$1 AND status<>'rejected'
                 ORDER BY created_at DESC LIMIT 1`, userID))
}

func (s *Store) CountAttestationsSince(userID string, since time.Time) (int, error) {
        var n int
        err := s.pool.QueryRow(s.ctx,
                `SELECT count(*) FROM attestations WHERE user_id=$1 AND status<>'rejected' AND created_at > $2`,
                userID, since).Scan(&n)
        return n, err
}

// CountAttestations — всего принятых аттестаций по статусу (кооп-цель
// сезона, /api/v1/season/goal). status="" — все принятые (кроме rejected);
// иначе — только аттестации с этим статусом («pending»/«batched»).
func (s *Store) CountAttestations(status string) (int, error) {
        if status == "" {
                var n int
                err := s.pool.QueryRow(s.ctx,
                        `SELECT count(*) FROM attestations WHERE status<>$1`,
                        model.AttStatusRejected).Scan(&n)
                return n, err
        }
        var n int
        err := s.pool.QueryRow(s.ctx,
                `SELECT count(*) FROM attestations WHERE status=$1`, status).Scan(&n)
        return n, err
}

// CountAttestationsByUser — то же по одному игроку (профиль: «всего
// аттестаций в батчах», без ограничения limit пагинации).
func (s *Store) CountAttestationsByUser(userID, status string) (int, error) {
        if status == "" {
                var n int
                err := s.pool.QueryRow(s.ctx,
                        `SELECT count(*) FROM attestations WHERE user_id=$1 AND status<>$2`,
                        userID, model.AttStatusRejected).Scan(&n)
                return n, err
        }
        var n int
        err := s.pool.QueryRow(s.ctx,
                `SELECT count(*) FROM attestations WHERE user_id=$1 AND status=$2`,
                userID, status).Scan(&n)
        return n, err
}

func (s *Store) SetAttestationIncluded(batchID int64, at time.Time, blockHeight int64) error {
        _, err := s.pool.Exec(s.ctx,
                `UPDATE batches SET included_at=$2, block_height=$3 WHERE id=$1`, batchID, at, blockHeight)
        return err
}

func (s *Store) scanAttestation(row pgx.Row) (*model.Attestation, error) {
        var a model.Attestation
        var created, ts time.Time
        var traceJSON string
        var ip *string
        err := row.Scan(&a.ID, &a.SpawnID, &a.UserID, &a.Point.Lat, &a.Point.Lng,
                &ts, &a.DeviceAttestation, &traceJSON, &a.Nullifier, &a.Status, &a.BatchID,
                &a.RejectReason, &ip, &created)
        if errors.Is(err, pgx.ErrNoRows) {
                return nil, store.ErrNotFound
        }
        if err != nil {
                return nil, err
        }
        a.Timestamp, a.CreatedAt = ts, created
        if ip != nil {
                a.IP = *ip
        }
        if a.SensorTrace, err = unmarshalTrace(traceJSON); err != nil {
                return nil, err
        }
        return &a, nil
}

// ── Nullifiers ──

func (s *Store) UseNullifier(hash, userID, pointHash string, at time.Time) error {
        _, err := s.pool.Exec(s.ctx,
                `INSERT INTO nullifiers (nullifier, user_id, point_hash, used_at) VALUES ($1,$2,$3,$4)`,
                hash, userID, pointHash, at)
        return mapErr(err)
}

func (s *Store) HasNullifier(hash string) (bool, error) {
        var ok bool
        err := s.pool.QueryRow(s.ctx,
                `SELECT EXISTS(SELECT 1 FROM nullifiers WHERE nullifier=$1)`, hash).Scan(&ok)
        return ok, err
}

// ── Batches ──

func (s *Store) NextBatchID() (int64, error) {
        var id int64
        err := s.pool.QueryRow(s.ctx, `SELECT nextval('batches_id_seq')`).Scan(&id)
        return id, err
}

func (s *Store) CreateBatch(b *model.Batch) error {
        _, err := s.pool.Exec(s.ctx,
                `INSERT INTO batches (id, merkle_root, tx_hash, tx_id, included_at, block_height,
                 attestations_count, seq_from, seq_to) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`,
                b.ID, b.MerkleRoot, b.TxHash, b.TxID, b.IncludedAt, b.BlockHeight, b.AttestationsCount, b.SeqFrom, b.SeqTo)
        return err
}

func (s *Store) UpdateBatch(b *model.Batch) error {
        ct, err := s.pool.Exec(s.ctx,
                `UPDATE batches SET tx_hash=$2, tx_id=$3, included_at=$4, block_height=$5 WHERE id=$1`,
                b.ID, b.TxHash, b.TxID, b.IncludedAt, b.BlockHeight)
        if err != nil {
                return err
        }
        if ct.RowsAffected() == 0 {
                return store.ErrNotFound
        }
        return nil
}

func (s *Store) Batches(limit int) ([]*model.Batch, error) {
        rows, err := s.pool.Query(s.ctx,
                `SELECT id, merkle_root, tx_hash, tx_id, included_at, block_height,
                 attestations_count, seq_from, seq_to
                 FROM batches ORDER BY id DESC LIMIT $1`, limit)
        if err != nil {
                return nil, err
        }
        defer rows.Close()
        var out []*model.Batch
        for rows.Next() {
                var b model.Batch
                if err := rows.Scan(&b.ID, &b.MerkleRoot, &b.TxHash, &b.TxID, &b.IncludedAt,
                        &b.BlockHeight, &b.AttestationsCount, &b.SeqFrom, &b.SeqTo); err != nil {
                        return nil, err
                }
                out = append(out, &b)
        }
        return out, rows.Err()
}

// ── Payouts (выплаты KERY игрокам) ──

func (s *Store) CreatePayout(p *model.Payout) error {
        return s.pool.QueryRow(s.ctx,
                `INSERT INTO payouts (user_id, address, amount_nit, status, created_at)
                 VALUES ($1, $2, $3, $4, $5) RETURNING id`,
                p.UserID, p.Address, p.AmountNit, p.Status, p.CreatedAt).Scan(&p.ID)
}

func (s *Store) UpdatePayout(p *model.Payout) error {
        ct, err := s.pool.Exec(s.ctx,
                `UPDATE payouts SET address=$2, status=$3, tx_hash=$4, block_height=$5,
                 attempts=$6, error=$7, sent_at=$8 WHERE id=$1`,
                p.ID, p.Address, p.Status, p.TxHash, p.BlockHeight, p.Attempts, p.Error, p.SentAt)
        if err != nil {
                return err
        }
        if ct.RowsAffected() == 0 {
                return store.ErrNotFound
        }
        return nil
}

func (s *Store) QueuedPayouts(limit int) ([]*model.Payout, error) {
        rows, err := s.pool.Query(s.ctx,
                `SELECT id, user_id::text, address, amount_nit, status, tx_hash, block_height,
                 attempts, error, created_at, sent_at
                 FROM payouts WHERE status='queued' ORDER BY id LIMIT $1`, limit)
        if err != nil {
                return nil, err
        }
        defer rows.Close()
        var out []*model.Payout
        for rows.Next() {
                p, err := scanPayout(rows)
                if err != nil {
                        return nil, err
                }
                out = append(out, p)
        }
        return out, rows.Err()
}

func (s *Store) QueuePendingPayouts(userID, address string) (int64, error) {
        ct, err := s.pool.Exec(s.ctx,
                `UPDATE payouts SET address=$2, status='queued'
                 WHERE user_id=$1 AND status='pending_address'`, userID, address)
        if err != nil {
                return 0, err
        }
        return ct.RowsAffected(), nil
}

func scanPayout(row pgx.Row) (*model.Payout, error) {
        var p model.Payout
        var created time.Time
        var sentAt *time.Time
        err := row.Scan(&p.ID, &p.UserID, &p.Address, &p.AmountNit, &p.Status, &p.TxHash,
                &p.BlockHeight, &p.Attempts, &p.Error, &created, &sentAt)
        if errors.Is(err, pgx.ErrNoRows) {
                return nil, store.ErrNotFound
        }
        if err != nil {
                return nil, err
        }
        p.CreatedAt = created
        p.SentAt = sentAt
        return &p, nil
}

func mapErr(err error) error {
        if err == nil {
                return nil
        }
        var pgErr interface{ SQLState() string }
        if errors.As(err, &pgErr) {
                switch pgErr.SQLState() {
                case "23505", "23514":
                        return store.ErrConflict
                case "23503":
                        return store.ErrNotFound
                }
        }
        return err
}
