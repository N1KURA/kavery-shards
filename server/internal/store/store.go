// Package store — интерфейс хранилища MVP-1 (ТЗ v1.1, раздел 5).
// Реализации: mem (dev/тесты), pg (PostgreSQL 15+ / PostGIS).
package store

import (
	"errors"
	"time"

	"shards/internal/model"
)

// ErrNotFound — объект не найден.
var ErrNotFound = errors.New("store: не найдено")

// ErrConflict — нарушение уникальности (nullifier, device_id и т.п.).
var ErrConflict = errors.New("store: конфликт")

// Store — полное хранилище доменных объектов.
type Store interface {
	Close() error

	// Users.
	CreateUser(u *model.User) error
	UserByID(id string) (*model.User, error)
	UserByDevice(deviceID string) (*model.User, error)
	UpdateUser(u *model.User) error

	// Spawns.
	CreateSpawn(s *model.Spawn) error
	SpawnByID(id string) (*model.Spawn, error)
	UpdateSpawn(s *model.Spawn) error
	// ActiveSpawnsInRadius — осколки в статусе active вокруг точки
	// (анти-кластер > 200 м).
	ActiveSpawnsInRadius(p model.GeoPoint, radiusM float64) ([]*model.Spawn, error)
	ActiveSpawnsByUser(userID string) ([]*model.Spawn, error)
	// ActiveSpawnsByUserInRadius — ТОЛЬКО свои спавны вокруг точки
	// (GET /spawns/nearby: чужие координаты не раскрываются, ТЗ п.4.2).
	ActiveSpawnsByUserInRadius(userID string, p model.GeoPoint, radiusM float64) ([]*model.Spawn, error)
	CountSpawnsSince(district string, since time.Time) (int, error)
	// HasSpawnSince — был ли у игрока спавн (любой статус) после since
	// (cooldown 120 с после claimed/expired, ТЗ п.4.3).
	HasSpawnSince(userID string, since time.Time) (bool, error)
	ExpireStaleSpawns(now time.Time) (expired int, err error)

	// Zones — закрытые партнёрские зоны.
	Zones() ([]*model.Zone, error)

	// Attestations.
	CreateAttestation(a *model.Attestation) error
	AttestationByID(id string) (*model.Attestation, error)
	AttestationsByUser(userID string, limit, offset int) ([]*model.Attestation, error)
	PendingAttestations(limit int) ([]*model.Attestation, error)
	MarkAttestationsBatched(ids []string, batchID int64) error
	LastAttestationByUser(userID string) (*model.Attestation, error)
	CountAttestationsSince(userID string, since time.Time) (int, error)
	SetAttestationIncluded(batchID int64, at time.Time, blockHeight int64) error
	// CountAttestations — всего принятых аттестаций по статусу (статистика
	// сезона/кооп-цели). status="" — все принятые (кроме rejected);
	// иначе — только аттестации с этим статусом («pending»/«batched»).
	CountAttestations(status string) (int, error)
	// CountAttestationsByUser — то же по одному игроку (профиль:
	// «всего аттестаций в батчах», без ограничения limit пагинации).
	CountAttestationsByUser(userID, status string) (int, error)

	// Nullifiers (уникальность «одна точка — одна аттестация», TTL 24 ч).
	UseNullifier(hash, userID, pointHash string, at time.Time) error
	HasNullifier(hash string) (bool, error)

	// Batches.
	NextBatchID() (int64, error)
	CreateBatch(b *model.Batch) error
	UpdateBatch(b *model.Batch) error
	Batches(limit int) ([]*model.Batch, error)

	// Payouts — выплаты KERY игрокам (PAYOUT_KEY_HEX/PAYOUT_ADDR):
	// запись при успешной аттестации, очередь воркера, привязка адреса.
	CreatePayout(p *model.Payout) error
	UpdatePayout(p *model.Payout) error
	// QueuedPayouts — очередь выплат (status='queued'), старые первыми.
	QueuedPayouts(limit int) ([]*model.Payout, error)
	// QueuePendingPayouts — при привязке/смене адреса кошелька все
	// pending_address-выплаты игрока получают адрес и уходят в queued.
	// Возвращает число переведённых записей.
	QueuePendingPayouts(userID, address string) (int64, error)
	// FreezeUserPayouts — теневой бан: queued/pending_address выплаты
	// игрока помечаются failed (заморожены до ручного разбора, не
	// отправляются; ТЗ п.6.3). Возвращает число затронутых записей.
	FreezeUserPayouts(userID, reason string) (int64, error)
}

// Cache — кэш hot-данных (Redis 7+ в prod, mem в тестах).
// Ключи ТЗ 5: heatmap:active_users, spawn:{id}, rate:{user_id}, nullifier:{hash}.
type Cache interface {
	Close() error
	// RememberNullifier — SET NX EX 24h; false если уже был (двойная защита
	// поверх PostgreSQL unique).
	RememberNullifier(hash string) (bool, error)
	// HeatmapTouch — отметка активности игрока (TTL 15 мин, ТЗ 3.1).
	HeatmapTouch(userID string, p model.GeoPoint) error
	// RateIncr — счётчик в скользящем окне; возвращает значение после инкремента.
	RateIncr(key string, window time.Duration) (int64, error)
	// RememberLocation — сохранить последнюю подтверждённую позицию игрока
	// (скан/аттестация) для анти-телепорт проверок (ТЗ п.4.3/п.5.6).
	// accM — заявленная точность фикса (м, ≥0). Сырые координаты живут
	// ≤24 ч ТОЛЬКО в кэше, не в PostgreSQL.
	RememberLocation(userID string, p model.GeoPoint, accM float64, at time.Time) error
	// LastLocation — последняя подтверждённая позиция (point, точность
	// фикса, время); ok=false, если записи нет или она старше окна
	// анти-телепорта.
	LastLocation(userID string) (p model.GeoPoint, accM float64, at time.Time, ok bool)
}
