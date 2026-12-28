// Package attestation — Attestation Service (ТЗ «закрыть читерство» п.5):
// полный конвейер проверок в фиксированном порядке:
//
//	JWT (router) → challenge → spawn/владелец → TEE-аттестация APK →
//	trace_incomplete → трасса (структура/геометрия/датчики) → mock →
//	nullifier/rate limit → успех (challenge потреблён, спавн claimed,
//	balance, payout только при verified) / отказ (rejected, без баланса).
//
// Ни одно поле клиента не является доказательством: подпись TEE-ключа,
// цепочка Google Hardware Attestation и формализованные правила трассы —
// единственные основания для награды и выплаты KERY.
package attestation

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"shards/internal/anticheat"
	"shards/internal/challenge"
	"shards/internal/geo"
	"shards/internal/model"
	"shards/internal/spawn"
	"shards/internal/store"
	"shards/internal/tee"
	"shards/internal/tracecheck"
)

// Параметры ТЗ.
const (
	ClaimRadiusM = 30.0 // финальная точка ≤30 м от спавна (дубль tracecheck)
	RatePerHour  = 6    // ≤6/час
	RatePerDay   = 30   // ≤30/день
)

// Error — отказ с HTTP-кодом и машиночитаемым кодом ошибки (попадает в
// ответ сервера и reject_reason; ТЗ п.5/п.9).
type Error struct {
	Code string // trace_incomplete_not_allowed, foreign_spawn, …
	HTTP int
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// CodeOf — машиночитаемый код ошибки ("" если не Error).
func CodeOf(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	if c := tracecheck.Code(err); c != "" {
		return c
	}
	return ""
}

// HTTPStatus — статус для API (422 по умолчанию).
func HTTPStatus(err error) int {
	if e, ok := err.(*Error); ok {
		return e.HTTP
	}
	return 422
}

func fail(code string, http int, format string, args ...any) *Error {
	return &Error{Code: code, HTTP: http, Msg: fmt.Sprintf("%s: %s", code, fmt.Sprintf(format, args...))}
}

// Malicious — причины, за которые инкрементируется счётчик флагов
// (ТЗ п.5.11, п.7). Остальные отказы — добросовестные (без флага).
func Malicious(err error) bool {
	switch CodeOf(err) {
	case "trace_incomplete_not_allowed", "mock_location", "foreign_spawn",
		"bad_device_attestation", "device_attestation_required",
		"impossible_speed", "no_movement", "sensors_static", "teleport",
		"replay", "device_proof_required", "trace_too_short":
		return true
	}
	return false
}

// Publisher — события WebSocket (ТЗ 3.6).
type Publisher interface {
	PublishBalanceUpdate(userID string, balance int64)
	PublishSpawnClaimed(spawnID string)
}

// RewardSink — хук выплат KERY: вызывается ТОЛЬКО после полного успеха
// (verified=true, флаги пусты, mock=false, trace_incomplete=false; ТЗ п.6).
type RewardSink interface {
	OnAttestationRewarded(userID string, amountNit int64, kaveryAddress, attestationID string)
}

// PlayIntegrity — опциональная серверная проверка Play Integrity
// (ТЗ п.2.4): включается, если заданы PLAY_INTEGRITY_PROJECT_ID + сервисный
// аккаунт; при включении требует MEETS_DEVICE_INTEGRITY.
type PlayIntegrity interface {
	Verify(token string) error
}

// Service — Attestation Service.
type Service struct {
	store      store.Store
	cache      store.Cache
	challenges *challenge.Service
	teeCfg     tee.Config
	flagger    *anticheat.Flagger
	pub        Publisher
	reward     RewardSink // выплаты KERY (опционально; nil — как раньше)
	pi         PlayIntegrity
	newUUID    func() string
	now        func() time.Time
}

// NewService — teeCfg обязателен (без него аттестации запрещены).
func NewService(st store.Store, c store.Cache, ch *challenge.Service, teeCfg tee.Config,
	pub Publisher, newUUID func() string) *Service {
	return &Service{
		store: st, cache: c, challenges: ch, teeCfg: teeCfg,
		flagger: anticheat.NewFlagger(nil), pub: pub, newUUID: newUUID, now: time.Now,
	}
}

// SetRewardSink — подключить выплаты KERY (payout.Service).
func (s *Service) SetRewardSink(rs RewardSink) { s.reward = rs }

// SetPlayIntegrity — подключить опциональную проверку Play Integrity.
func (s *Service) SetPlayIntegrity(pi PlayIntegrity) { s.pi = pi }

// WithNow — часы сервиса (тесты: просроченные challenge/TTL).
func (s *Service) WithNow(f func() time.Time) *Service {
	if f != nil {
		s.now = f
	}
	return s
}

// SetOnBan — хук теневого бана (заморозка выплат, ТЗ п.6.3).
func (s *Service) SetOnBan(f anticheat.OnBan) { s.flagger = anticheat.NewFlagger(f) }

// Request — тело POST /api/v1/attestations (ТЗ п.5/п.9).
type Request struct {
	SpawnID     string               `json:"spawn_id"`
	Timestamp   int64                `json:"timestamp"` // мс
	Point       model.GeoPoint       `json:"point"`     // должен совпадать с последней точкой ±1 м
	ChallengeID string               `json:"challenge_id"`
	DeviceAtt   *model.DeviceProof   `json:"device_attestation"`
	SensorTrace []model.SensorSample `json:"sensor_trace"`
	TraceHash   string               `json:"trace_hash"` // SHA256(canonical_json(sensor_trace))
	// TraceIncomplete удалён как путь к награде (ТЗ п.3): поле не принимается —
	// true → отказ trace_incomplete_not_allowed + флаг.
	TraceIncomplete *bool  `json:"trace_incomplete,omitempty"`
	MockDetected    bool   `json:"mock_detected"`
	Nullifier       string `json:"nullifier"`
	// PlayIntegrityToken — опционально: требуется, если сервер настроил
	// Play Integrity (PLAY_INTEGRITY_PROJECT_ID).
	PlayIntegrityToken string `json:"play_integrity_token,omitempty"`
}

// Result — исход подачи.
type Result struct {
	Attestation *model.Attestation `json:"attestation,omitempty"`
	Balance     int64              `json:"balance,omitempty"`
	Reward      int64              `json:"reward,omitempty"`
	Accepted    bool               `json:"accepted"`
}

// Submit — полный конвейер ТЗ п.5 (порядок проверок фиксирован).
func (s *Service) Submit(userID string, req Request, ip string) (*Result, error) {
	now := s.now()

	u, err := s.store.UserByID(userID)
	if err != nil {
		return nil, err
	}
	// Теневой бан (ТЗ п.7): scan/attestation → 403 shadowbanned.
	if u.ShadowBan {
		return nil, fail("shadowbanned", 403, "аттестации не принимаются (теневой бан)")
	}

	// ── 1. challenge: валиден, не использован, не истёк, user+spawn совпадают ──
	ch, cerr := s.challenges.CheckValid(req.ChallengeID, challenge.KindAttestation, userID, req.SpawnID)
	if cerr != nil {
		if errors.Is(cerr, challenge.ErrUsed) {
			// Повторное использование challenge/трассы — replay (ТЗ п.11.8).
			return nil, s.rejectAndFlag(u, nil, "", fail("replay", 409, "challenge уже использован"))
		}
		if errors.Is(cerr, challenge.ErrMismatch) {
			return nil, s.rejectAndFlag(u, nil, "", fail("foreign_spawn", 403, "challenge привязан к другому пользователю/осколку"))
		}
		return nil, fail("challenge_invalid", 403, "challenge не валиден: %v", cerr)
	}

	// ── 2. spawn существует, active, TTL не истёк, spawn.user_id == user ──
	sp, err := s.store.SpawnByID(req.SpawnID)
	if err != nil {
		return nil, fail("spawn_not_found", 404, "осколок не найден")
	}
	if sp.Status != model.SpawnStatusActive {
		return nil, fail("spawn_not_active", 409, "осколок уже не активен")
	}
	if now.After(sp.ExpiresAt) {
		s.expire(sp)
		return nil, fail("spawn_expired", 409, "TTL осколка истёк")
	}
	if sp.UserID != "" && sp.UserID != userID {
		return nil, s.rejectAndFlag(u, sp, "", fail("foreign_spawn", 403, "осколок выдан другому игроку"))
	}

	// ── 3. TEE device_attestation валиден (ТЗ п.2) ──
	if req.DeviceAtt == nil || len(req.DeviceAtt.CertChain) == 0 {
		return nil, s.rejectAndFlag(u, sp, "device_attestation_required",
			fail("device_attestation_required", 403, "требуется TEE-аттестация устройства"))
	}
	if req.DeviceAtt.ChallengeID != "" && req.DeviceAtt.ChallengeID != req.ChallengeID {
		return nil, s.rejectAndFlag(u, sp, "bad_device_attestation",
			fail("bad_device_attestation", 403, "challenge_id в аттестации не совпадает"))
	}
	// Подпись: SHA256(challenge_hex | "|" | spawn_id | "|" | trace_hash) —
	// сервер строит payload сам, клиентские поля не доверены (ТЗ п.5).
	traceHashDeclared := strings.ToLower(strings.TrimSpace(req.TraceHash))
	payload := req.SpawnID + "|" + traceHashDeclared
	// Свежая TEE-аттестация обязательна на каждую подачу (ТЗ п.2.1: новый
	// ключ под каждый challenge) — цепочка полностью проверяется ниже;
	// «подпись тем же ключом или свежей TEE-аттестацией» (ТЗ п.2.2).
	attRes, verr := s.teeCfg.Verify(req.DeviceAtt.CertChain, req.DeviceAtt.SignatureBase64, ch.Nonce, payload)
	if verr != nil {
		return nil, s.rejectAndFlag(u, sp, "bad_device_attestation",
			fail("bad_device_attestation", 403, "TEE-аттестация не прошла: %v", verr))
	}

	// ── 4. trace_incomplete запрещён как путь к награде (ТЗ п.3/п.5.4) ──
	if req.TraceIncomplete != nil && *req.TraceIncomplete {
		return nil, s.rejectAndFlag(u, sp, "trace_incomplete_not_allowed",
			fail("trace_incomplete_not_allowed", 422, "trace_incomplete не принимается: требуется полная трасса 12–20 точек"))
	}

	// ── 5. trace_hash: подписан именно присланная трасса ──
	computed := TraceHash(req.SensorTrace)
	if traceHashDeclared == "" || traceHashDeclared != computed {
		return nil, s.rejectAndFlag(u, sp, "trace_hash_mismatch",
			fail("trace_hash_mismatch", 422, "trace_hash не совпадает с canonical_json(sensor_trace)"))
	}

	// ── 6. трасса: структура, GPS-геометрия, датчики (ТЗ п.5.5–5.7) ──
	lastConfirmedPoint, lastConfirmedAt, hasLast := s.cache.LastLocation(userID)
	tcv := tracecheck.Input{Trace: req.SensorTrace, Spawn: sp.Point}
	if hasLast {
		tcv.LastConfirmed = &lastConfirmedPoint
		tcv.LastConfirmedAge = now.Sub(lastConfirmedAt).Seconds()
		if tcv.LastConfirmedAge < 0 {
			tcv.LastConfirmedAge = 0
		}
	}
	if terr := tracecheck.Validate(tcv); terr != nil {
		return nil, s.rejectAndFlag(u, sp, "", terr)
	}

	// point в теле — должен совпадать с последней точкой трассы ±1 м (ТЗ п.9).
	last := req.SensorTrace[len(req.SensorTrace)-1]
	lastPoint := model.GeoPoint{Lat: last.Lat, Lng: last.Lng}
	if req.Point.Lat != 0 || req.Point.Lng != 0 {
		if geo.DistanceM(req.Point, lastPoint) > 1.0 {
			return nil, fail("point_mismatch", 422, "point не совпадает с последней точкой трассы (±1 м)")
		}
	}

	// ── 7. mock_detected → отказ + флаг (поле клиента — не доказательство,
	// но true нельзя игнорировать: ТЗ п.3/п.5.8) ──
	if req.MockDetected || req.DeviceAtt.MockDetected {
		return nil, s.rejectAndFlag(u, sp, "mock_location",
			fail("mock_location", 422, "обнаружена подмена геолокации"))
	}

	// ── 8. Play Integrity (опционально; при включении на сервере — обязателен) ──
	if s.pi != nil {
		if err := s.pi.Verify(req.PlayIntegrityToken); err != nil {
			return nil, s.rejectAndFlag(u, sp, "play_integrity_failed",
				fail("play_integrity_failed", 403, "Play Integrity не пройдена: %v", err))
		}
	}

	// ── 9. nullifier не использован; rate limit ──
	nullifier := spawn.NullifierFor(userID, sp.Point)
	if fresh, _ := s.cache.RememberNullifier(nullifier); !fresh {
		return nil, s.rejectAndFlag(u, sp, "replay", fail("replay", 409, "nullifier уже использован (повтор трассы)"))
	}
	if err := s.store.UseNullifier(nullifier, userID, pointHash(sp.Point), now); err != nil {
		return nil, s.rejectAndFlag(u, sp, "replay", fail("replay", 409, "nullifier уже использован"))
	}
	hCount, err := s.cache.RateIncr("h:"+userID+":"+hourBucket(now), time.Hour)
	if err == nil && hCount > RatePerHour {
		return nil, fail("rate_limited", 429, "rate limit: ≤6/час, ≤30/день")
	}
	dCount, err := s.store.CountAttestationsSince(userID, now.Add(-24*time.Hour))
	if err == nil && dCount >= RatePerDay {
		return nil, fail("rate_limited", 429, "rate limit: ≤6/час, ≤30/день")
	}

	// ── 10. успех: challenge потреблён, spawn claimed, аттестация pending ──
	if _, cerr := s.challenges.ConsumeValid(req.ChallengeID, challenge.KindAttestation, userID, req.SpawnID); cerr != nil {
		// Параллельный запрос успел потребить challenge — replay.
		return nil, s.rejectAndFlag(u, sp, "replay", fail("replay", 409, "challenge уже использован"))
	}
	sp.Status = model.SpawnStatusClaimed
	sp.ClaimedBy = userID
	sp.Nullifier = nullifier
	sp.SeedServer = sp.SeedFinal // раскрытие для публичной проверки (ТЗ 3.1 п.7)
	if err := s.store.UpdateSpawn(sp); err != nil {
		return nil, err
	}

	a := &model.Attestation{
		ID:                s.newUUID(),
		SpawnID:           sp.ID,
		UserID:            userID,
		Point:             lastPoint,
		Timestamp:         now,
		DeviceAttestation: fmt.Sprintf("tee:%s", attRes.KeyFingerprint[:16]),
		SensorTrace:       req.SensorTrace,
		Nullifier:         nullifier,
		Status:            model.AttStatusPending,
		ChallengeID:       req.ChallengeID,
		TraceHash:         computed,
		DeviceKeyFP:       attRes.KeyFingerprint,
		Verified:          true,
		MockDetected:      false,
		IP:                ip,
		CreatedAt:         now,
	}
	if err := s.store.CreateAttestation(a); err != nil {
		return nil, err
	}
	// Баланс в PostgreSQL (только здесь; при отказе — ноль изменений).
	reward := sp.Reward
	u.Balance += reward
	u.Reputation = clampRep(u.Reputation + 1)
	// Привязка TEE-ключа: обновляется при каждой успешной подаче (новый
	// ключ на каждый challenge — ТЗ п.2.1; отпечаток предыдущего — в аттестации).
	u.DeviceKeyFP = attRes.KeyFingerprint
	if err := s.store.UpdateUser(u); err != nil {
		return nil, err
	}
	// Последняя подтверждённая позиция (анти-телепорт; только кэш, не БД).
	_ = s.cache.RememberLocation(userID, lastPoint, now)

	// Выплата KERY — только за проверенную аттестацию (ТЗ п.6.1):
	// verified=true, флаги пусты, mock=false, trace_incomplete=false —
	// сюда попадаем только при полном успехе; payout-хук получает
	// attestation_id для трассируемости. Ошибка выплат приём не отменяет.
	if s.reward != nil {
		s.reward.OnAttestationRewarded(userID, reward, u.KaveryAddress, a.ID)
	}
	if s.pub != nil {
		s.pub.PublishBalanceUpdate(userID, u.Balance)
		s.pub.PublishSpawnClaimed(sp.ID)
	}
	return &Result{Attestation: a, Balance: u.Balance, Reward: reward, Accepted: true}, nil
}

// rejectAndFlag — отказ с сохранением rejected-аттестации (если осколок
// известен), инкрементом флага для malicious-причин и нулевыми изменениями
// баланса/выплат (ТЗ п.5.11). Возвращает исходную ошибку для HTTP-ответа.
func (s *Service) rejectAndFlag(u *model.User, sp *model.Spawn, flagReason string, err error) error {
	a := &model.Attestation{
		ID:           s.newUUID(),
		UserID:       u.ID,
		Status:       model.AttStatusRejected,
		RejectReason: CodeOf(err),
		CreatedAt:    s.now(),
	}
	if sp != nil {
		a.SpawnID = sp.ID
		a.Point = sp.Point
	}
	_ = s.store.CreateAttestation(a)
	// Флаги — только для malicious-причин (ТЗ п.5.11/п.7).
	reason := flagReason
	if reason == "" {
		reason = CodeOf(err)
	}
	if reason != "" && Malicious(err) {
		s.flagger.AddFlag(u, reason)
		_ = s.store.UpdateUser(u)
	}
	return err
}

func (s *Service) expire(sp *model.Spawn) {
	sp.Status = model.SpawnStatusExpired
	sp.SeedServer = sp.SeedFinal
	_ = s.store.UpdateSpawn(sp)
}

// TraceHash — SHA256(canonical_json(sensor_trace)): json.Marshal структуры
// model.SensorSample (поля в порядке объявления, компактно).
func TraceHash(trace []model.SensorSample) string {
	b, err := json.Marshal(trace)
	if err != nil {
		return ""
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// pointHash — хеш точки для nullifiers.point_hash.
func pointHash(p model.GeoPoint) string {
	h := sha256.Sum256([]byte(fmt.Sprintf("%.6f,%.6f", p.Lat, p.Lng)))
	return hex.EncodeToString(h[:])
}

func hourBucket(t time.Time) string { return t.UTC().Format("2006010215") }

func clampRep(v int) int {
	if v > 100 {
		return 100
	}
	if v < 0 {
		return 0
	}
	return v
}
