// Package cache — кэш-реализации store.Cache: mem (тесты/dev) и redis (prod).
package cache

import (
	"context"
	"math"
	"strconv"
	"strings"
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

// HeatmapTTL — срок активности игрока в heatmap (ТЗ 3.1: TTL 15 мин).
const HeatmapTTL = 15 * time.Minute

// Mem — потокобезопасный кэш в памяти.
type Mem struct {
	mu    sync.Mutex
	rows  map[string]*memRow
	users map[string]*userRow
	locs  map[string]*locRow
}

// userRow — запись heatmap с моментом, до которого игрок «активен».
type userRow struct {
	point model.GeoPoint
	until time.Time
}

func NewMem() *Mem {
	return &Mem{rows: map[string]*memRow{}, users: map[string]*userRow{}, locs: map[string]*locRow{}}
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
	m.users[userID] = &userRow{point: cp, until: time.Now().Add(HeatmapTTL)}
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

// locRow — последняя подтверждённая позиция игрока (анти-телепорт).
// acc — заявленная точность фикса (м): нужна, чтобы отличить шум GPS
// (Wi-Fi/сотовый фикс «прыгнул» на сотни метров при accuracy ≤30 м) от
// настоящего телепорта (полевой баг 29.12: честный игрок ловил 3×teleport
// и теневой бан за один стоящий прыжок сети).
type locRow struct {
	point model.GeoPoint
	acc   float64
	at    time.Time
}

// LocationTTL — срок хранения последней позиции в кэше (окно анти-
// телепорта; сырые координаты в БД не попадают, ТЗ п.7: без координат в логах).
const LocationTTL = 24 * time.Hour

func (m *Mem) RememberLocation(userID string, p model.GeoPoint, accM float64, at time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.locs[userID] = &locRow{point: p, acc: accM, at: at}
	return nil
}

func (m *Mem) LastLocation(userID string) (model.GeoPoint, float64, time.Time, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.locs[userID]
	if !ok || time.Since(r.at) > LocationTTL {
		return model.GeoPoint{}, 0, time.Time{}, false
	}
	return r.point, r.acc, r.at, true
}

// ActivePlayers — число активных игроков в heatmap (для мониторинга):
// записи старше TTL 15 мин считаются недействительными.
func (m *Mem) ActivePlayers() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, r := range m.users {
		if time.Now().Before(r.until) {
			n++
		}
	}
	return n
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
	// ТЗ 3.1/5: heatmap активных игроков, TTL 15 мин — на КАЖДОГО игрока.
	// Позиция — только квантованная ячейка ~1 км, не сырые координаты.
	// Индекс heatmap:active_users (ZSET, score = время касания) — для подсчёта
	// активных; чистится от протухших записей при чтении.
	now := time.Now()
	pipe := r.rdb.Pipeline()
	pipe.Set(r.ctx, "heatmap:pos:"+userID, formatPoint(quantize(p)), HeatmapTTL)
	pipe.ZAdd(r.ctx, "heatmap:active_users", redis.Z{Score: float64(now.Unix()), Member: userID})
	_, err := pipe.Exec(r.ctx)
	return err
}

// ActivePlayers — число игроков, активных за последние 15 мин.
func (r *Redis) ActivePlayers() (int64, error) {
	cutoff := strconv.FormatFloat(float64(time.Now().Add(-HeatmapTTL).Unix()), 'f', 0, 64)
	if err := r.rdb.ZRemRangeByScore(r.ctx, "heatmap:active_users", "-inf", "("+cutoff).Err(); err != nil {
		return 0, err
	}
	return r.rdb.ZCount(r.ctx, "heatmap:active_users", "("+cutoff, "+inf").Result()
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

// RememberLocation / LastLocation — последняя подтверждённая позиция
// (анти-телепорт, ТЗ п.4.3): ключ loc:{user_id} «lat,lng,acc,unix_ms»
// (v2; старый формат «lat,lng,unix_ms» читается как acc=0) с TTL 24 ч.
// Сырые координаты живут только в кэше (в PostgreSQL и логах их нет).
const locationTTL = 24 * time.Hour

func (r *Redis) RememberLocation(userID string, p model.GeoPoint, accM float64, at time.Time) error {
	v := formatPoint(p) + "," + strconv.FormatFloat(accM, 'f', 1, 64) + "," + strconv.FormatInt(at.UnixMilli(), 10)
	return r.rdb.Set(r.ctx, "loc:"+userID, v, locationTTL).Err()
}

func (r *Redis) LastLocation(userID string) (model.GeoPoint, float64, time.Time, bool) {
	s, err := r.rdb.Get(r.ctx, "loc:"+userID).Result()
	if err != nil {
		return model.GeoPoint{}, 0, time.Time{}, false
	}
	parts := strings.Split(s, ",")
	if len(parts) != 3 && len(parts) != 4 {
		return model.GeoPoint{}, 0, time.Time{}, false
	}
	lat, err1 := strconv.ParseFloat(parts[0], 64)
	lng, err2 := strconv.ParseFloat(parts[1], 64)
	var acc float64
	if len(parts) == 4 {
		if acc, err1 = strconv.ParseFloat(parts[2], 64); err1 != nil {
			return model.GeoPoint{}, 0, time.Time{}, false
		}
		if acc < 0 {
			acc = 0
		}
	}
	ms, err3 := strconv.ParseInt(parts[len(parts)-1], 10, 64)
	if err2 != nil || err3 != nil {
		return model.GeoPoint{}, 0, time.Time{}, false
	}
	at := time.UnixMilli(ms)
	if time.Since(at) > locationTTL {
		return model.GeoPoint{}, 0, time.Time{}, false
	}
	return model.GeoPoint{Lat: lat, Lng: lng}, acc, at, true
}

func formatPoint(p model.GeoPoint) string {
	return strconv.FormatFloat(p.Lat, 'f', 6, 64) + "," + strconv.FormatFloat(p.Lng, 'f', 6, 64)
}
