// Package challenge — одноразовые challenge для TEE-подписи устройства
// (ТЗ «закрыть читерство» п.2/п.9): POST /api/v1/device/challenge,
// /attestations/challenge. TTL 60 с (ATTEST_CHALLENGE_TTL), одноразовость
// (used_at), привязка: register → device_id; device_proof → user;
// attestation → user + spawn.
package challenge

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// Kind — вид challenge.
type Kind string

const (
	KindRegister    Kind = "register"
	KindDeviceProof Kind = "device_proof"
	KindAttestation Kind = "attestation"
)

// DefaultTTL — время жизни challenge (env ATTEST_CHALLENGE_TTL).
const DefaultTTL = 60 * time.Second

// Ошибки (тексты — в HTTP-ответы; ТЗ п.5/п.7).
var (
	ErrNotFound = errors.New("challenge не найден")
	ErrExpired  = errors.New("challenge истёк (TTL 60 с)")
	ErrUsed     = errors.New("challenge уже использован (одноразовый)")
	ErrMismatch = errors.New("challenge не соответствует пользователю/осколку")
	ErrKind     = errors.New("challenge другого вида")
)

// Challenge — запись выданного challenge.
type Challenge struct {
	ID        string     `json:"challenge_id"`
	Nonce     string     `json:"challenge_hex"` // hex, вшивается в AndroidKeyStore
	Kind      Kind       `json:"kind"`
	UserID    string     `json:"-"`
	SpawnID   string     `json:"-"`
	DeviceID  string     `json:"-"`
	ExpiresAt time.Time  `json:"-"`
	UsedAt    *time.Time `json:"-"`
}

// Issued — ответ API.
type Issued struct {
	ChallengeID  string `json:"challenge_id"`
	ChallengeHex string `json:"challenge_hex"`
	ExpiresAtMS  int64  `json:"expires_at_ms"`
}

// Store — персистентность challenge (PG в проде, mem в тестах/dev).
type Store interface {
	Create(ch *Challenge) error
	// Get — чтение без потребления (валидация привязки ДО одноразового
	// потребления: чужая попытка не сжигает чужой challenge).
	Get(id string) (*Challenge, error)
	// Consume — атомарно пометить использованным; false, если уже был
	// (одноразовость на уровне БД: UPDATE ... WHERE used_at IS NULL).
	Consume(id string, at time.Time) (bool, error)
	// DeleteExpired — служебная чистка.
	DeleteExpired(now time.Time) (int64, error)
}

// Service — выдача/потребление challenge.
type Service struct {
	store Store
	ttl   time.Duration
	newID func() string
	now   func() time.Time
}

// NewService — ttl ≤ 0 → DefaultTTL (60 с).
func NewService(st Store, newID func() string) *Service {
	return &Service{store: st, ttl: DefaultTTL, newID: newID, now: time.Now}
}

// WithTTL / WithNow — параметры тестов.
func (s *Service) WithTTL(d time.Duration) *Service {
	if d > 0 {
		s.ttl = d
	}
	return s
}

func (s *Service) WithNow(f func() time.Time) *Service {
	if f != nil {
		s.now = f
	}
	return s
}

// Issue — выдать новый одноразовый challenge (nonce = 16 случайных байт hex).
func (s *Service) Issue(kind Kind, userID, spawnID, deviceID string) (*Challenge, error) {
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return nil, err
	}
	ch := &Challenge{
		ID:        s.newID(),
		Nonce:     hex.EncodeToString(raw),
		Kind:      kind,
		UserID:    userID,
		SpawnID:   spawnID,
		DeviceID:  deviceID,
		ExpiresAt: s.now().Add(s.ttl),
	}
	if err := s.store.Create(ch); err != nil {
		return nil, err
	}
	return ch, nil
}

// IssueOut — Issue + ответ API.
func (s *Service) IssueOut(kind Kind, userID, spawnID, deviceID string) (*Challenge, *Issued, error) {
	ch, err := s.Issue(kind, userID, spawnID, deviceID)
	if err != nil {
		return nil, nil, err
	}
	return ch, &Issued{
		ChallengeID:  ch.ID,
		ChallengeHex: ch.Nonce,
		ExpiresAtMS:  ch.ExpiresAt.UnixMilli(),
	}, nil
}

// CheckValid — валидация БЕЗ потребления (ТЗ п.5.10: challenge помечается
// использованным только при прохождении ВСЕХ проверок; ранняя проверка —
// только чтение, чужая попытка не сжигает challenge владельца).
func (s *Service) CheckValid(id string, kind Kind, userID, spawnID string) (*Challenge, error) {
	if id == "" {
		return nil, ErrNotFound
	}
	ch, err := s.store.Get(id)
	if err != nil {
		return nil, err
	}
	if ch.Kind != kind {
		return nil, ErrKind
	}
	if userID != "" && ch.UserID != userID {
		return nil, ErrMismatch
	}
	if spawnID != "" && ch.SpawnID != spawnID {
		return nil, ErrMismatch
	}
	if s.now().After(ch.ExpiresAt) {
		return nil, ErrExpired
	}
	if ch.UsedAt != nil {
		return nil, ErrUsed
	}
	return ch, nil
}

// ConsumeValid — валидация с одноразовым потреблением (ТЗ п.5.10):
// существует, нужного вида, привязан к user (+spawn), не истёк, не
// использован; потребление атомарно и происходит ТОЛЬКО после всех
// проверок (чужая попытка не сжигает challenge владельца).
func (s *Service) ConsumeValid(id string, kind Kind, userID, spawnID string) (*Challenge, error) {
	if id == "" {
		return nil, ErrNotFound
	}
	ch, err := s.store.Get(id)
	if err != nil {
		return nil, err
	}
	if ch.Kind != kind {
		return nil, ErrKind
	}
	if userID != "" && ch.UserID != userID {
		return nil, ErrMismatch
	}
	if spawnID != "" && ch.SpawnID != spawnID {
		return nil, ErrMismatch
	}
	if s.now().After(ch.ExpiresAt) {
		return nil, ErrExpired
	}
	// Атомарное потребление: false — параллельный запрос успел раньше.
	ok, err := s.store.Consume(id, s.now())
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrUsed
	}
	return ch, nil
}

// String — для логов (без координат/device_id).
func (ch *Challenge) String() string {
	return fmt.Sprintf("challenge=%s kind=%s", short(ch.ID), ch.Kind)
}

func short(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	return s
}
