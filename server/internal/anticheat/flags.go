package anticheat

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"

	"shards/internal/model"
)

// FlagsToShadowBan — порог теневого бана (ТЗ п.7): ≥3 флагов →
// shadowban=true. Счётчик attempt_flags растёт только на malicious-причины.

// OnBan — хук при переходе в теневой бан (main.go: заморозка выплат
// queued/pending_address → failed, ТЗ п.6.3).
type OnBan func(userID string)

// Flagger — учёт флагов попыток и теневой бан.
type Flagger struct {
	onBan OnBan
}

// NewFlagger — onBan может быть nil (выплаты отключены).
func NewFlagger(onBan OnBan) *Flagger { return &Flagger{onBan: onBan} }

// UIDHash — хеш идентификатора для журналов (ТЗ п.7: в общий journald
// user_id не пишется, только uid_hash=sha256(user_id)[:8]; сырые координаты
// и device_id в логи не попадают).
func UIDHash(userID string) string {
	h := sha256.Sum256([]byte(userID))
	return hex.EncodeToString(h[:])[:8]
}

// AddFlag — инкремент флага пользователю (ТЗ п.5.11, п.7): причина в
// user.flags, счётчик attempt_flags++, при ≥3 → теневой бан + заморозка
// выплат. Пишет журнал с reason и uid_hash.
func (f *Flagger) AddFlag(u *model.User, reason string) {
	u.Flags = appendFlag(u.Flags, reason)
	u.AttemptFlags++
	if u.AttemptFlags >= FlagsToShadowBan && !u.ShadowBan {
		u.ShadowBan = true
		log.Printf("[anticheat] shadowban: uid_hash=%s reason=%s flags=%d", UIDHash(u.ID), reason, u.AttemptFlags)
		if f.onBan != nil {
			f.onBan(u.ID)
		}
	} else {
		log.Printf("[anticheat] flag: uid_hash=%s reason=%s flags=%d", UIDHash(u.ID), reason, u.AttemptFlags)
	}
}

// FlagReason — строковое представление флага (для reject_reason).
func FlagReason(reason string) string { return fmt.Sprintf("flag:%s", reason) }
