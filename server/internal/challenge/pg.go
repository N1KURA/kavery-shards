package challenge

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore — персистентность challenge в PostgreSQL (таблица
// device_challenges из миграции 0003_anticheat.sql): одноразовость
// обеспечивается UPDATE ... WHERE used_at IS NULL на стороне БД.
type PGStore struct {
	pool *pgxpool.Pool
	ctx  context.Context
}

// NewPGStore — пул pgx (pg.Store.Pool()).
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool, ctx: context.Background()}
}

func (p *PGStore) Create(ch *Challenge) error {
	_, err := p.pool.Exec(p.ctx,
		`INSERT INTO device_challenges (id, user_id, spawn_id, device_id, nonce, kind, expires_at, created_at)
		 VALUES ($1, NULLIF($2,'')::uuid, NULLIF($3,'')::uuid, $4, $5, $6, $7, now())`,
		ch.ID, ch.UserID, ch.SpawnID, ch.DeviceID, ch.Nonce, string(ch.Kind), ch.ExpiresAt)
	return err
}

// Get — чтение без потребления (валидация привязки до одноразового Consume).
// user_id/spawn_id/device_id в таблице nullable: register/device_proof-
// challenge хранят NULL user_id/spawn_id, у attestation-challenge device_id
// пуст. Без COALESCE pgx при Scan(NULL → *string) возвращает ошибку, которая
// мапилась на ErrNotFound: живой challenge выглядел «не найденным»
// (полевой баг: POST /auth/register → 403 challenge_invalid «challenge не
// найден» при записи в device_challenges с used_at IS NULL; тем же багом
// был бы сломан и скан с kind=device_proof — spawn_id NULL).
func (p *PGStore) Get(id string) (*Challenge, error) {
	row := p.pool.QueryRow(p.ctx,
		`SELECT COALESCE(user_id::text, ''), COALESCE(spawn_id::text, ''), COALESCE(device_id, ''), nonce, kind, expires_at, used_at
		 FROM device_challenges WHERE id=$1`, id)
	var ch Challenge
	var kind string
	var usedAt *time.Time
	err := row.Scan(&ch.UserID, &ch.SpawnID, &ch.DeviceID, &ch.Nonce, &kind, &ch.ExpiresAt, &usedAt)
	if err != nil {
		return nil, ErrNotFound
	}
	ch.ID = id
	ch.Kind = Kind(kind)
	ch.UsedAt = usedAt
	return &ch, nil
}

// Consume — атомарное потребление: true только если used_at был NULL
// (одноразовость на стороне БД, ТЗ п.5/п.8).
func (p *PGStore) Consume(id string, at time.Time) (bool, error) {
	ct, err := p.pool.Exec(p.ctx,
		`UPDATE device_challenges SET used_at=$2 WHERE id=$1 AND used_at IS NULL`, id, at)
	if err != nil {
		return false, err
	}
	return ct.RowsAffected() > 0, nil
}

func (p *PGStore) DeleteExpired(now time.Time) (int64, error) {
	ct, err := p.pool.Exec(p.ctx,
		`DELETE FROM device_challenges WHERE expires_at < $1`, now.Add(-time.Minute))
	if err != nil {
		return 0, err
	}
	return ct.RowsAffected(), nil
}
