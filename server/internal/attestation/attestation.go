// Package attestation — Attestation Service MVP-1 (ТЗ v1.1, раздел 3.2):
// проверки по порядку, nullifier, rate limit, анти-фрод, награда, события.
package attestation

import (
        "crypto/sha256"
        "encoding/hex"
        "errors"
        "fmt"
        "time"

        "shards/internal/anticheat"
        "shards/internal/geo"
        "shards/internal/model"
        "shards/internal/spawn"
        "shards/internal/store"
)

// Параметры ТЗ 3.2.
const (
        ClaimRadiusM = 30.0 // точка в радиусе 30 м от спавна
        RatePerHour  = 6    // ≤6/час
        RatePerDay   = 30   // ≤30/день
        NullifierTTL = 24 * time.Hour
        SigWindowSec = 30.0 // максимальная длительность сенсорной трассы
)

// Publisher — события WebSocket (ТЗ 3.6).
type Publisher interface {
        PublishBalanceUpdate(userID string, balance int64)
        PublishSpawnClaimed(spawnID string)
}

// Service — Attestation Service.
type Service struct {
        store    store.Store
        cache    store.Cache
        verifier DeviceVerifier
        pub      Publisher
        newUUID  func() string
        now      func() time.Time
}

// DeviceVerifier — проверка device attestation (п.4; фоллбек basic).
type DeviceVerifier interface {
        Verify(token string) error
}

// NewService.
func NewService(st store.Store, c store.Cache, ver DeviceVerifier, pub Publisher, newUUID func() string) *Service {
        return &Service{store: st, cache: c, verifier: ver, pub: pub, newUUID: newUUID, now: time.Now}
}

// Request — тело POST /api/v1/attestations.
type Request struct {
        SpawnID           string               `json:"spawn_id"`
        Timestamp         int64                `json:"timestamp"` // мс
        Point             model.GeoPoint       `json:"point"`
        DeviceAttestation string               `json:"device_attestation"`
        SensorTrace       []model.SensorSample `json:"sensor_trace"`
        Nullifier         string               `json:"nullifier"`
}

// Result — исход подачи.
type Result struct {
        Attestation *model.Attestation `json:"attestation,omitempty"`
        Balance     int64              `json:"balance,omitempty"`
        Reward      int64              `json:"reward,omitempty"`
        Accepted    bool               `json:"accepted"`
}

// Ошибки проверки (текст попадает в reject_reason — ТЗ 3.2, ТЗ 9.4).
var (
        ErrSpawnNotFound  = errors.New("осколок не найден")
        ErrSpawnNotActive = errors.New("осколок не активен")
        ErrSpawnExpired   = errors.New("TTL осколка истёк")
        ErrTimestamp      = errors.New("timestamp вне TTL")
        ErrTooFar         = errors.New("точка дальше 30 м от осколка")
        ErrDeviceAtt      = errors.New("device attestation невалиден")
        ErrSensorTrace    = errors.New("sensor_trace не прошёл проверку")
        ErrNullifierUsed  = errors.New("nullifier уже использован")
        ErrRateLimited    = errors.New("rate limit: ≤6/час, ≤30/день")
        ErrShadowBanned   = errors.New("аттестации не принимаются (теневой бан)")
        ErrFraudScore     = errors.New("anti-fraud score выше порога")
)

// Submit — полный конвейер ТЗ 3.2. Проверки по порядку, без сокращений.
func (s *Service) Submit(userID string, req Request, ip string, ipDevices int) (*Result, error) {
        now := s.now()

        u, err := s.store.UserByID(userID)
        if err != nil {
                return nil, err
        }
        if u.ShadowBan {
                return nil, ErrShadowBanned
        }

        // 1. spawn_id активен, TTL не истёк.
        sp, err := s.store.SpawnByID(req.SpawnID)
        if err != nil {
                return nil, ErrSpawnNotFound
        }
        if sp.Status != model.SpawnStatusActive {
                return nil, ErrSpawnNotActive
        }
        if now.After(sp.ExpiresAt) {
                s.expire(sp)
                return nil, ErrSpawnExpired
        }

        // 2. timestamp в пределах TTL (окно TTL осколка от его создания).
        reqTime := time.UnixMilli(req.Timestamp)
        if reqTime.Before(sp.CreatedAt.Add(-30*time.Second)) || reqTime.After(sp.ExpiresAt.Add(30*time.Second)) {
                return nil, ErrTimestamp
        }

        // 3. point в радиусе 30 м от спавна.
        if geo.DistanceM(req.Point, sp.Point) > ClaimRadiusM {
                return nil, ErrTooFar
        }

        // 4. device_attestation валиден.
        if err := s.verifier.Verify(req.DeviceAttestation); err != nil {
                return nil, ErrDeviceAtt
        }

        a := &model.Attestation{
                ID:                s.newUUID(),
                SpawnID:           sp.ID,
                UserID:            userID,
                Point:             req.Point,
                Timestamp:         reqTime,
                DeviceAttestation: req.DeviceAttestation,
                SensorTrace:       req.SensorTrace,
                Nullifier:         req.Nullifier,
                Status:            model.AttStatusPending,
                IP:                ip,
                CreatedAt:         now,
        }

        // 5. sensor_trace: длина ≥3, непрерывность, согласованность датчиков.
        flags := anticheat.Checker{}.Check(u, a, nil, ipDevices).Flags
        if hasFlag(flags, "sensor_trace_too_short", "sensor_trace_discontinuous",
                "sensor_trace_time_backwards") {
                a.Status = model.AttStatusRejected
                a.RejectReason = ErrSensorTrace.Error()
                _ = s.store.CreateAttestation(a)
                return nil, ErrSensorTrace
        }

        // 6. nullifier не использован (PostgreSQL unique + Redis TTL 24 ч).
        // Сервер вычисляет nullifier сам: H(сид игрока ‖ хеш точки осколка).
        // Клиентское поле совместимо с будущим ZK (ТЗ 6.5), но не является
        // источником истины.
        a.Nullifier = spawn.NullifierFor(userID, sp.Point)
        if req.Nullifier != "" && req.Nullifier != a.Nullifier {
                // Расхождение не фатально: поле клиента игнорируется.
                _ = req.Nullifier
        }
        if fresh, _ := s.cache.RememberNullifier(a.Nullifier); !fresh {
                return nil, ErrNullifierUsed
        }
        if err := s.store.UseNullifier(a.Nullifier, userID, pointHash(sp.Point), now); err != nil {
                return nil, ErrNullifierUsed
        }

        // 7. Rate limit: ≤6/час, ≤30/день.
        hCount, err := s.cache.RateIncr("h:"+userID+":"+hourBucket(now), time.Hour)
        if err == nil && hCount > RatePerHour {
                return nil, ErrRateLimited
        }
        dCount, err := s.store.CountAttestationsSince(userID, now.Add(-24*time.Hour))
        if err == nil && dCount >= RatePerDay {
                return nil, ErrRateLimited
        }

        // 8. Anti-fraud score (ТЗ 3.5): телепортация, гладкая траектория,
        // много устройств с одного IP.
        last, _ := s.store.LastAttestationByUser(userID)
        ac := anticheat.Checker{}.Check(u, a, last, ipDevices)
        if ac.Score >= 1.0 {
                a.Status = model.AttStatusRejected
                a.RejectReason = ErrFraudScore.Error()
                _ = s.store.CreateAttestation(a)
                s.applyFlags(u, ac.Flags)
                return nil, ErrFraudScore
        }
        if len(ac.Flags) > 0 {
                s.applyFlags(u, ac.Flags)
        }

        // Успех (ТЗ 3.2): spawn claimed, аттестация pending, награда в PostgreSQL,
        // в очередь батча — статусом pending; WebSocket balance:update.
        sp.Status = model.SpawnStatusClaimed
        sp.ClaimedBy = userID
        sp.Nullifier = a.Nullifier
        sp.SeedServer = sp.SeedFinal // раскрытие для публичной проверки (ТЗ 3.1 п.7)
        if err := s.store.UpdateSpawn(sp); err != nil {
                return nil, err
        }
        if err := s.store.CreateAttestation(a); err != nil {
                return nil, err
        }
        reward := sp.Reward
        u.Balance += reward
        u.Reputation = clampRep(u.Reputation + anticheat.ReputationDelta(nil))
        if err := s.store.UpdateUser(u); err != nil {
                return nil, err
        }
        if s.pub != nil {
                s.pub.PublishBalanceUpdate(userID, u.Balance)
                s.pub.PublishSpawnClaimed(sp.ID)
        }
        return &Result{Attestation: a, Balance: u.Balance, Reward: reward, Accepted: true}, nil
}

func (s *Service) expire(sp *model.Spawn) {
        sp.Status = model.SpawnStatusExpired
        sp.SeedServer = sp.SeedFinal
        _ = s.store.UpdateSpawn(sp)
}

func (s *Service) applyFlags(u *model.User, flags []string) {
        if len(flags) == 0 {
                return
        }
        u.Flags = append(u.Flags, flags...)
        u.Reputation = clampRep(u.Reputation + anticheat.ReputationDelta(flags))
        if anticheat.ShouldShadowBan(u.Flags) {
                u.ShadowBan = true
        }
        _ = s.store.UpdateUser(u)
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

func hasFlag(flags []string, want ...string) bool {
        for _, f := range flags {
                for _, w := range want {
                        if f == w {
                                return true
                        }
                }
        }
        return false
}
