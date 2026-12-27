// Package mem — хранилище в памяти: dev-режим и тесты без внешних сервисов.
package mem

import (
        "fmt"
        "math"
        "sync"
        "time"

        "shards/internal/model"
        "shards/internal/store"
)

// Store — потокобезопасная in-memory реализация store.Store.
type Store struct {
        mu           sync.RWMutex
        users        map[string]*model.User
        usersByDev   map[string]string
        spawns       map[string]*model.Spawn
        zones        []*model.Zone
        attestations map[string]*model.Attestation
        attSeq       []string
        nullifiers   map[string]*nullifierRow
        batches      map[int64]*model.Batch
        batchSeq     int64
        payouts      map[int64]*model.Payout
        payoutSeq    int64
}

type nullifierRow struct {
        userID    string
        pointHash string
        usedAt    time.Time
}

// New — пустое хранилище.
func New() *Store {
        return &Store{
                users:        map[string]*model.User{},
                usersByDev:   map[string]string{},
                spawns:       map[string]*model.Spawn{},
                attestations: map[string]*model.Attestation{},
                nullifiers:   map[string]*nullifierRow{},
                batches:      map[int64]*model.Batch{},
                payouts:      map[int64]*model.Payout{},
        }
}

// AddZones — стартовые партнёрские зоны (в pg они приходят из таблицы zones).
func (s *Store) AddZones(zones ...*model.Zone) {
        s.mu.Lock()
        defer s.mu.Unlock()
        s.zones = append(s.zones, zones...)
}

func (s *Store) Close() error { return nil }

// ── Users ──

func (s *Store) CreateUser(u *model.User) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.usersByDev[u.DeviceID]; ok {
                return store.ErrConflict
        }
        cp := *u
        s.users[u.ID] = &cp
        s.usersByDev[u.DeviceID] = u.ID
        return nil
}

func (s *Store) UserByID(id string) (*model.User, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        u, ok := s.users[id]
        if !ok {
                return nil, store.ErrNotFound
        }
        cp := *u
        return &cp, nil
}

func (s *Store) UserByDevice(deviceID string) (*model.User, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        id, ok := s.usersByDev[deviceID]
        if !ok {
                return nil, store.ErrNotFound
        }
        cp := *s.users[id]
        return &cp, nil
}

func (s *Store) UpdateUser(u *model.User) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.users[u.ID]; !ok {
                return store.ErrNotFound
        }
        cp := *u
        s.users[u.ID] = &cp
        return nil
}

// ── Spawns ──

func (s *Store) CreateSpawn(sp *model.Spawn) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.spawns[sp.ID]; ok {
                return store.ErrConflict
        }
        cp := *sp
        s.spawns[sp.ID] = &cp
        return nil
}

func (s *Store) SpawnByID(id string) (*model.Spawn, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        sp, ok := s.spawns[id]
        if !ok {
                return nil, store.ErrNotFound
        }
        cp := *sp
        return &cp, nil
}

func (s *Store) UpdateSpawn(sp *model.Spawn) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.spawns[sp.ID]; !ok {
                return store.ErrNotFound
        }
        cp := *sp
        s.spawns[sp.ID] = &cp
        return nil
}

func (s *Store) ActiveSpawnsInRadius(p model.GeoPoint, radiusM float64) ([]*model.Spawn, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        var out []*model.Spawn
        for _, sp := range s.spawns {
                if sp.Status != model.SpawnStatusActive {
                        continue
                }
                if dist(sp.Point, p) <= radiusM {
                        cp := *sp
                        out = append(out, &cp)
                }
        }
        return out, nil
}

func (s *Store) ActiveSpawnsByUser(userID string) ([]*model.Spawn, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        var out []*model.Spawn
        for _, sp := range s.spawns {
                if sp.Status == model.SpawnStatusActive && sp.CreatedBy == userID {
                        cp := *sp
                        out = append(out, &cp)
                }
        }
        return out, nil
}

func (s *Store) CountSpawnsSince(district string, since time.Time) (int, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        n := 0
        for _, sp := range s.spawns {
                if sp.District == district && sp.CreatedAt.After(since) {
                        n++
                }
        }
        return n, nil
}

// ExpireStaleSpawns — переводит истёкшие active-осколки в expired
// и раскрывает seed_server (ТЗ 3.1 п.7: раскрытие для публичной проверки).
func (s *Store) ExpireStaleSpawns(now time.Time) (int, error) {
        s.mu.Lock()
        defer s.mu.Unlock()
        n := 0
        for _, sp := range s.spawns {
                if sp.Status == model.SpawnStatusActive && now.After(sp.ExpiresAt) {
                        sp.Status = model.SpawnStatusExpired
                        n++
                }
        }
        return n, nil
}

// ── Zones ──

func (s *Store) Zones() ([]*model.Zone, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        out := make([]*model.Zone, len(s.zones))
        for i, z := range s.zones {
                cp := *z
                out[i] = &cp
        }
        return out, nil
}

// ── Attestations ──

func (s *Store) CreateAttestation(a *model.Attestation) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.attestations[a.ID]; ok {
                return store.ErrConflict
        }
        cp := *a
        s.attestations[a.ID] = &cp
        s.attSeq = append(s.attSeq, a.ID)
        return nil
}

func (s *Store) AttestationByID(id string) (*model.Attestation, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        a, ok := s.attestations[id]
        if !ok {
                return nil, store.ErrNotFound
        }
        cp := *a
        return &cp, nil
}

func (s *Store) AttestationsByUser(userID string, limit, offset int) ([]*model.Attestation, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        var out []*model.Attestation
        // attSeq хранит порядок создания — идём с конца (новые сверху).
        for i := len(s.attSeq) - 1; i >= 0; i-- {
                a := s.attestations[s.attSeq[i]]
                if a.UserID != userID {
                        continue
                }
                if offset > 0 {
                        offset--
                        continue
                }
                if limit > 0 && len(out) >= limit {
                        break
                }
                cp := *a
                out = append(out, &cp)
        }
        return out, nil
}

func (s *Store) PendingAttestations(limit int) ([]*model.Attestation, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        var out []*model.Attestation
        for _, id := range s.attSeq {
                a := s.attestations[id]
                if a.Status == model.AttStatusPending {
                        cp := *a
                        out = append(out, &cp)
                        if limit > 0 && len(out) >= limit {
                                break
                        }
                }
        }
        return out, nil
}

func (s *Store) MarkAttestationsBatched(ids []string, batchID int64) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        for _, id := range ids {
                a, ok := s.attestations[id]
                if !ok {
                        return fmt.Errorf("mem: аттестация %s исчезла", id)
                }
                a.Status = model.AttStatusBatched
                a.BatchID = batchID
        }
        return nil
}

func (s *Store) LastAttestationByUser(userID string) (*model.Attestation, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        for i := len(s.attSeq) - 1; i >= 0; i-- {
                a := s.attestations[s.attSeq[i]]
                if a.UserID == userID && a.Status != model.AttStatusRejected {
                        cp := *a
                        return &cp, nil
                }
        }
        return nil, store.ErrNotFound
}

func (s *Store) CountAttestationsSince(userID string, since time.Time) (int, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        n := 0
        for _, a := range s.attestations {
                if a.UserID == userID && a.CreatedAt.After(since) && a.Status != model.AttStatusRejected {
                        n++
                }
        }
        return n, nil
}

// CountAttestations — всего принятых аттестаций по статусу (кооп-цель
// сезона, /api/v1/season/goal). status="" — все принятые (кроме rejected).
func (s *Store) CountAttestations(status string) (int, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        n := 0
        for _, a := range s.attestations {
                if status == "" {
                        if a.Status != model.AttStatusRejected {
                                n++
                        }
                } else if a.Status == status {
                        n++
                }
        }
        return n, nil
}

// CountAttestationsByUser — то же по одному игроку (профиль: «всего
// аттестаций в батчах» без limit пагинации).
func (s *Store) CountAttestationsByUser(userID, status string) (int, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        n := 0
        for _, a := range s.attestations {
                if a.UserID != userID {
                        continue
                }
                if status == "" {
                        if a.Status != model.AttStatusRejected {
                                n++
                        }
                } else if a.Status == status {
                        n++
                }
        }
        return n, nil
}


func (s *Store) SetAttestationIncluded(batchID int64, at time.Time, blockHeight int64) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        b, ok := s.batches[batchID]
        if !ok {
                return store.ErrNotFound
        }
        b.IncludedAt = &at
        b.BlockHeight = blockHeight
        return nil
}

// ── Nullifiers ──

func (s *Store) UseNullifier(hash, userID, pointHash string, at time.Time) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.nullifiers[hash]; ok {
                return store.ErrConflict
        }
        s.nullifiers[hash] = &nullifierRow{userID: userID, pointHash: pointHash, usedAt: at}
        return nil
}

func (s *Store) HasNullifier(hash string) (bool, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        _, ok := s.nullifiers[hash]
        return ok, nil
}

// ── Batches ──

func (s *Store) NextBatchID() (int64, error) {
        s.mu.Lock()
        defer s.mu.Unlock()
        s.batchSeq++
        return s.batchSeq, nil
}

func (s *Store) CreateBatch(b *model.Batch) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.batches[b.ID]; ok {
                return store.ErrConflict
        }
        cp := *b
        s.batches[b.ID] = &cp
        return nil
}

func (s *Store) UpdateBatch(b *model.Batch) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.batches[b.ID]; !ok {
                return store.ErrNotFound
        }
        cp := *b
        s.batches[b.ID] = &cp
        return nil
}

func (s *Store) Batches(limit int) ([]*model.Batch, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        var out []*model.Batch
        for i := s.batchSeq; i > 0 && (limit <= 0 || len(out) < limit); i-- {
                if b, ok := s.batches[i]; ok {
                        cp := *b
                        out = append(out, &cp)
                }
        }
        return out, nil
}

// ── Payouts (выплаты KERY игрокам) ──

func (s *Store) CreatePayout(p *model.Payout) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        s.payoutSeq++
        p.ID = s.payoutSeq
        cp := *p
        s.payouts[p.ID] = &cp
        return nil
}

func (s *Store) UpdatePayout(p *model.Payout) error {
        s.mu.Lock()
        defer s.mu.Unlock()
        if _, ok := s.payouts[p.ID]; !ok {
                return store.ErrNotFound
        }
        cp := *p
        s.payouts[p.ID] = &cp
        return nil
}

func (s *Store) QueuedPayouts(limit int) ([]*model.Payout, error) {
        s.mu.RLock()
        defer s.mu.RUnlock()
        var out []*model.Payout
        for i := int64(1); i <= s.payoutSeq && (limit <= 0 || len(out) < limit); i++ {
                if p, ok := s.payouts[i]; ok && p.Status == model.PayoutStatusQueued {
                        cp := *p
                        out = append(out, &cp)
                }
        }
        return out, nil
}

func (s *Store) QueuePendingPayouts(userID, address string) (int64, error) {
        s.mu.Lock()
        defer s.mu.Unlock()
        var n int64
        for _, p := range s.payouts {
                if p.UserID == userID && p.Status == model.PayoutStatusPendingAddress {
                        p.Address = address
                        p.Status = model.PayoutStatusQueued
                        n++
                }
        }
        return n, nil
}

// PayoutsByUser — копии выплат игрока по возрастанию id (тесты/отладка;
// в pg-режиме аналогичный список даёт SELECT ... FROM payouts WHERE user_id=…).
func (s *Store) PayoutsByUser(userID string) []*model.Payout {
        s.mu.RLock()
        defer s.mu.RUnlock()
        var out []*model.Payout
        for i := int64(1); i <= s.payoutSeq; i++ {
                if p, ok := s.payouts[i]; ok && p.UserID == userID {
                        cp := *p
                        out = append(out, &cp)
                }
        }
        return out
}

func dist(a, b model.GeoPoint) float64 {
        // Локальный гаверсинус, чтобы mem не тянул geo (без цикла импортов).
        const R = 6371008.8
        const p = 3.141592653589793 / 180
        la1 := a.Lat * p
        la2 := b.Lat * p
        dla := (b.Lat - a.Lat) * p
        dlo := (b.Lng - a.Lng) * p
        sinDla := 0.5 - 0.5*math.Cos(2*dla)
        sinDlo := 0.5 - 0.5*math.Cos(2*dlo)
        hv := sinDla + math.Cos(la1)*math.Cos(la2)*sinDlo
        if hv > 1 {
                hv = 1
        }
        return 2 * R * math.Asin(math.Sqrt(hv))
}
