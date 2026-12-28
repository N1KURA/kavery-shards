-- Kavery Shards — античит (миграция 0003): закрытие читерства и
-- несанкционированного спавна. Выплаты KERY только за доказанный
-- реальный поход (ТЗ «закрыть читерство»):
--   • персональные спавны (spawns.user_id);
--   • TEE-аттестация устройства (users.device_key_fp, device_challenges);
--   • счётчик флагов попыток (users.attempt_flags) — теневой бан при ≥3;
--   • трасса движения (attestations.trace_hash/challenge_id/device_key_fp/
--     verified/mock_detected);
--   • трассируемость выплат (payouts.attestation_id).
-- Применение: psql "$DATABASE_URL" -f migrations/0003_anticheat.sql
-- (сервер Shards с MIGRATE=true выполняет те же statements при старте).

-- Персональный спавн: осколок выдаётся конкретному игроку. Старые
-- истёкшие записи (до миграции) остаются с NULL — «доисторические».
ALTER TABLE spawns ADD COLUMN IF NOT EXISTS user_id UUID;
CREATE INDEX IF NOT EXISTS spawns_user_status_idx ON spawns (user_id, status);

-- Привязка TEE-ключа устройства и флаги попыток. shadow_ban уже был в
-- 0001 — здесь только новые колонки.
ALTER TABLE users ADD COLUMN IF NOT EXISTS device_key_fp TEXT NOT NULL DEFAULT '';
ALTER TABLE users ADD COLUMN IF NOT EXISTS attempt_flags INT NOT NULL DEFAULT 0;

-- Одноразовые challenge (TTL 60 с) для TEE-подписи: kind —
-- register | device_proof | attestation. nonce — hex challenge, который
-- клиент вшивает в AndroidKeyStore (setAttestationChallenge).
-- Одноразовость: used_at ставится при первом подтверждённом использовании.
CREATE TABLE IF NOT EXISTS device_challenges (
    id         TEXT PRIMARY KEY,          -- случайный идентификатор challenge
    user_id    UUID,                      -- для authed-видов (device_proof/attestation)
    spawn_id   UUID,                      -- привязка attestation-challenge к осколку
    device_id  TEXT,                      -- device_id из запроса (register)
    nonce      TEXT NOT NULL,             -- hex challenge (байты вшиваются в ключ)
    kind       TEXT NOT NULL,             -- register|device_proof|attestation
    expires_at TIMESTAMPTZ NOT NULL,      -- issued_at + ATTEST_CHALLENGE_TTL (60 с)
    used_at    TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS device_challenges_user_idx ON device_challenges (user_id, created_at);

-- Аттестации: результат проверок трассы и TEE.
ALTER TABLE attestations ADD COLUMN IF NOT EXISTS challenge_id TEXT NOT NULL DEFAULT '';
ALTER TABLE attestations ADD COLUMN IF NOT EXISTS trace_hash TEXT NOT NULL DEFAULT '';
ALTER TABLE attestations ADD COLUMN IF NOT EXISTS device_key_fp TEXT NOT NULL DEFAULT '';
ALTER TABLE attestations ADD COLUMN IF NOT EXISTS verified BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE attestations ADD COLUMN IF NOT EXISTS mock_detected BOOLEAN NOT NULL DEFAULT FALSE;

-- Выплаты: ссылка на аттестацию-основание (трассируемость; payout создаётся
-- только для verified=true при пустых флагах).
ALTER TABLE payouts ADD COLUMN IF NOT EXISTS attestation_id UUID;
