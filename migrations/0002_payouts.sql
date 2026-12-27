-- Kavery Shards — выплаты KERY игрокам (миграция 0002).
-- Таблица payouts — зеркало награды за принятые аттестации в цепи:
-- воркер переводит KERY с выплатного адреса (PAYOUT_ADDR) на адрес игрока
-- (users.kavery_address) обычным Transfer'ом с fee=0.
-- Применение: psql "$DATABASE_URL" -f migrations/0002_payouts.sql
-- (сервер Shards с MIGRATE=true создаёт её сам при старте; для БД,
-- поднятых ранее, таблица добавляется идемпотентно).

CREATE TABLE IF NOT EXISTS payouts (
    id           BIGSERIAL PRIMARY KEY,
    user_id      UUID        NOT NULL,                     -- игрок (users.id)
    address      TEXT        NOT NULL DEFAULT '',          -- получатель «0x»+40 hex; пусто → pending_address
    amount_nit   BIGINT      NOT NULL,                     -- сумма в нитах (1 KERY = 1 000 000 нит)
    status       TEXT        NOT NULL DEFAULT 'pending_address',
                                                           -- pending_address|queued|sent|failed
    tx_hash      TEXT        NOT NULL DEFAULT '',          -- id транзакции Kavery (SHA256 payload)
    block_height BIGINT      NOT NULL DEFAULT 0,
    attempts     INT         NOT NULL DEFAULT 0,           -- попытки отправки (ретраи с backoff)
    error        TEXT        NOT NULL DEFAULT '',          -- последняя ошибка отправки
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    sent_at      TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS payouts_user_idx   ON payouts (user_id, created_at);
CREATE INDEX IF NOT EXISTS payouts_status_idx ON payouts (status, id);
