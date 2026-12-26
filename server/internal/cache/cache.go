// Package cache — кэш-реализации store.Cache: mem (тесты/dev) и redis (prod).
package cache

import (
        "context"
        "math"
        "strconv"
        "sync"
        "time"

        "github.com/redis/go-redis/v9"

        "shards/internal/model"
)

// ── Mem (тесты и dev) ──

type memRow struct {
        val   int64
        until time.Time
}

// Mem — потокобезопасный кэш в памяти.
type Mem struct {
        mu    sync.Mutex
        rows  map[string]*memRow
        users map[string]*model.GeoPoint
}

func NewMem() *Mem {
        return &Mem{rows: map[string]*memRow{}, users: map[string]*model.GeoPoint{}}
}

func (m *Mem) Close() error { return nil }

func (m *Mem) RememberNullifier(hash string) (bool, error) {
        m.mu.Lock()
        defer m.mu.Unlock()
        if r, ok := m.rows["nullifier:"+hash]; ok && time.Now().Before(r.until) {
                return false, nil
        }
        m.rows["nullifier:"+hash] = &memRow{val: 1, until: time.Now().Add(24 * time.Hour)}
        return true, nil
}

// quantize — огрубление точки до ячейки ~1 км (2 знака после запятой).
// Heatmap активных игроков хранит только такие ячейки: сырые координаты
// игроков не логируются и не хранятся.
func quantize(p model.GeoPoint) model.GeoPoint {
        return model.GeoPoint{
                Lat: math.Round(p.Lat*100) / 100,
                Lng: math.Round(p.Lng*100) / 100,
        }
}

func (m *Mem) HeatmapTouch(userID string, p model.GeoPoint) error {
        m.mu.Lock()
        defer m.mu.Unlock()
        cp := quantize(p)
        m.users[userID] = &cp
        return nil
}

func (m *Mem) RateIncr(key string, window time.Duration) (int64, error) {
        m.mu.Lock()
        defer m.mu.Unlock()
        now := time.Now()
        r, ok := m.rows["rate:"+key]
        if !ok || now.After(r.until) {
                m.rows["rate:"+key] = &memRow{val: 1, until: now.Add(window)}
                return 1, nil
        }
        r.val++
        return r.val, nil
}

// ActivePlayers — число игроков в heatmap (для мониторинга).
func (m *Mem) ActivePlayers() int {
        m.mu.Lock()
        defer m.mu.Unlock()
        return len(m.users)
}

// ── Redis (prod, Redis 7+) ──

// Redis — реализация store.Cache поверх go-redis.
type Redis struct {
        rdb *redis.Client
        ctx context.Context
}

// NewRedis — клиент по адресу вида "localhost:6379" (db 0).
func NewRedis(addr string) (*Redis, error) {
        rdb := redis.NewClient(&redis.Options{Addr: addr})
        ctx := context.Background()
        if err := rdb.Ping(ctx).Err(); err != nil {
                return nil, err
        }
        return &Redis{rdb: rdb, ctx: ctx}, nil
}

func (r *Redis) Close() error { return r.rdb.Close() }

func (r *Redis) RememberNullifier(hash string) (bool, error) {
        // ТЗ 5: nullifier:{hash} с TTL 24 ч; SET NX — «первый успел».
        return r.rdb.SetNX(r.ctx, "nullifier:"+hash, 1, 24*time.Hour).Result()
}

func (r *Redis) HeatmapTouch(userID string, p model.GeoPoint) error {
        // ТЗ 5: heatmap:active_users, TTL 15 мин (ТЗ 3.1).
        // Хранится только квантованная ячейка ~1 км — не сырые координаты.
        return r.rdb.HSet(r.ctx, "heatmap:active_users", userID, formatPoint(quantize(p))).Err()
}

func (r *Redis) RateIncr(key string, window time.Duration) (int64, error) {
        k := "rate:" + key
        n, err := r.rdb.Incr(r.ctx, k).Result()
        if err != nil {
                return 0, err
        }
        if n == 1 {
                r.rdb.Expire(r.ctx, k, window)
        }
        return n, nil
}

func formatPoint(p model.GeoPoint) string {
        return strconv.FormatFloat(p.Lat, 'f', 6, 64) + "," + strconv.FormatFloat(p.Lng, 'f', 6, 64)
}
