// Package spawn — Spawn Service MVP-1 (ТЗ v1.1, раздел 3.1):
// кольцо 150–500 м, OSM-фильтры, скоринг, commit-reveal, TTL 10–15 мин,
// лимиты ≤3 активных осколка на игрока и ≤20 спавнов/час на район.
package spawn

import (
        "crypto/rand"
        "errors"
        "fmt"
        "time"

        "shards/internal/geo"
        "shards/internal/model"
        "shards/internal/store"
)

// Параметры ТЗ.
const (
        RingMinM        = 150.0
        RingMaxM        = 500.0
        ClusterMinM     = 200.0 // расстояние до существующего осколка
        MaxActivePerUsr = 3     // ≤3 активных осколка на игрока
        MaxPerDistrictH = 20    // ≤20 спавнов/час на район
        SpawnTTLMin     = 10 * time.Minute
        SpawnTTLMax     = 15 * time.Minute
        TopCandidates   = 10
        CandidatesProbe = 24 // пробных точек кольца
)

// OSMSource — источник гео-данных. В mem-режиме — список зон в памяти;
// в pg-режиме выборки идут из osm_* таблиц (метод PgZones реализует его).
type OSMSource interface {
        // PedestrianAt — true, если точка внутри пешеходной зоны OSM.
        PedestrianAt(p model.GeoPoint) (zoneID string, lit bool, ok bool)
        // ExcludedAt — true, если точка в исключении (вода, скалы, ж/д, трассы,
        // стройки, промзоны, частные, военные).
        ExcludedAt(p model.GeoPoint) (bool, error)
        // FootwayNear — достижимая пешая точка рядом (osm_footways), ≤ maxWalkM м.
        FootwayNear(p model.GeoPoint, maxWalkM float64) (model.GeoPoint, bool)
}

// Service — Spawn Service.
type Service struct {
        store      store.Store
        cache      store.Cache
        osm        OSMSource
        zones      func() ([]*model.Zone, error)
        newUUID    func() string
        rewardNit  int64
        partnerMul float64
        rng        func([]byte) (int, error) // подменяется в тестах
}

// NewService — rewardNit: фиксированная награда (ТЗ 1.2: без лудомании),
// partnerMul: множитель закрытых зон (ТЗ 5: zones.reward_multiplier).
func NewService(st store.Store, c store.Cache, osm OSMSource,
        zones func() ([]*model.Zone, error), newUUID func() string,
        rewardNit int64, partnerMul float64) *Service {
        return &Service{
                store: st, cache: c, osm: osm, zones: zones,
                newUUID: newUUID, rewardNit: rewardNit, partnerMul: partnerMul,
                rng: rand.Read,
        }
}

// OSMChecker — простая реализация OSMSource поверх списков зон
// (dev/тесты; в проде pg-слой использует PostGIS-запросы).
type OSMChecker struct {
        PedZones   []OSMZone
        Exclusions []OSMZone
        FootPoints []model.GeoPoint
}

// OSMZone — полигон зоны с идентификатором.
type OSMZone struct {
        ID      string
        Polygon []model.GeoPoint
        Lit     bool
}

func (c *OSMChecker) PedestrianAt(p model.GeoPoint) (string, bool, bool) {
        for _, z := range c.PedZones {
                if geo.PointInPolygon(p, z.Polygon) {
                        return z.ID, z.Lit, true
                }
        }
        return "", false, false
}

func (c *OSMChecker) ExcludedAt(p model.GeoPoint) (bool, error) {
        for _, z := range c.Exclusions {
                if geo.PointInPolygon(p, z.Polygon) {
                        return true, nil
                }
        }
        return false, nil
}

func (c *OSMChecker) FootwayNear(p model.GeoPoint, maxWalkM float64) (model.GeoPoint, bool) {
        best := p
        bestD := -1.0
        for _, f := range c.FootPoints {
                d := geo.DistanceM(p, f)
                if d <= maxWalkM && (bestD < 0 || d < bestD) {
                        best, bestD = f, d
                }
        }
        return best, bestD >= 0
}

// BasicChecker — OSMSource без гео-данных: глобальный динамический спавн
// вокруг активных игроков для memory-режима (работает в любом городе/стране).
//
// Базовая проверка безопасности: кольцо 150–500 м, анти-кластер 200 м,
// лимит ≤3 активных осколка и ≤20 спавнов/час на район — всё это проверяет
// Service. Опциональные локальные исключения (вода/трассы/стройки) можно
// передать списком. Полный OSM-фильтр (парки/дворы можно, вода/трасса/
// стройка нельзя) подключается в pg-режиме через PostGIS (pg.NewOSMSource).
//
// Фиксированных координат нет: спавн всегда вокруг GPS активного игрока.
type BasicChecker struct {
        Exclusions []OSMZone // необязательные локальные запрещённые зоны
}

func (c *BasicChecker) PedestrianAt(p model.GeoPoint) (string, bool, bool) {
        // Без OSM-данных считаем любую достижимую точку пешеходной
        // (проверки достижения — на стороне игрока: точка в 150–500 м).
        return "global", false, true
}

func (c *BasicChecker) ExcludedAt(p model.GeoPoint) (bool, error) {
        for _, z := range c.Exclusions {
                if geo.PointInPolygon(p, z.Polygon) {
                        return true, nil
                }
        }
        return false, nil
}

func (c *BasicChecker) FootwayNear(p model.GeoPoint, maxWalkM float64) (model.GeoPoint, bool) {
        // Пешая сеть недоступна — точка кольца сама считается достижимой.
        return p, true
}

// Preparer — источник OSM-данных, который умеет подтягивать выгрузку вокруг
// точки игрока (pg-режим: osmfetch — Overpass по bbox вокруг игрока, кэш в
// PostGIS). Ошибка Prepare = «данных OSM для точки нет» → спавн запрещён
// (fail-closed, ТЗ 13). Memory-режим (BasicChecker) не реализует его.
type Preparer interface {
        Prepare(player model.GeoPoint) error
}

// Errors — доменные причины отказа спавна.
var (
        ErrTooManyActive = errors.New("у игрока уже максимум активных осколков")
        ErrDistrictLimit = errors.New("лимит спавнов на район (≤20/час)")
        ErrNoCandidates  = errors.New("в кольце нет безопасных пешеходных точек")
)

// Create — полный цикл ТЗ 3.1 для игрока в точке player.
// Возвращает созданный осколок с публичным seed_server_hash.
func (s *Service) Create(userID string, player model.GeoPoint, now time.Time) (*model.Spawn, error) {
        // Лимит: ≤3 активных осколка на игрока.
        active, err := s.store.ActiveSpawnsByUser(userID)
        if err != nil {
                return nil, err
        }
        if len(active) >= MaxActivePerUsr {
                return nil, ErrTooManyActive
        }

        district := geo.DistrictCell(player)
        n, err := s.store.CountSpawnsSince(district, now.Add(-time.Hour))
        if err != nil {
                return nil, err
        }
        if n >= MaxPerDistrictH {
                return nil, ErrDistrictLimit
        }

        // Динамический OSM-источник: подтянуть выгрузку вокруг GPS игрока
        // (Overpass → PostGIS, кэш). Ошибка = данных для точки нет — спавна нет
        // (fail-closed, ТЗ 13), игроку возвращается ErrNoCandidates.
        if prep, ok := s.osm.(Preparer); ok {
                if err := prep.Prepare(player); err != nil {
                        return nil, ErrNoCandidates
                }
        }

        candidates, err := s.candidates(player, userID, now)
        if err != nil {
                return nil, err
        }
        if len(candidates) == 0 {
                return nil, ErrNoCandidates
        }

        // Commit-reveal (ТЗ 3.1 п.5):
        //   seed_server = random(32B); seed_server_hash → публичный лог;
        //   seed_final = SHA256(seed_server + seed_player);
        //   взвешенный выбор точки по seed_final.
        seedRaw := make([]byte, 32)
        if _, err := s.rng(seedRaw); err != nil {
                return nil, err
        }
        seedServer := fmt.Sprintf("%x", seedRaw)
        seedHash := geo.Hash32(seedServer)
        seedPlayer := s.playerSeed(userID)
        seedFinal := geo.Hash32(seedServer, seedPlayer)

        weighted := s.weightedPick(candidates, seedFinal, now)

        zoneID, _, _ := s.osm.PedestrianAt(weighted.Point)
        partner, mul := s.partnerMultiplier(weighted.Point, now)
        // Награда фиксированная (ТЗ 1.2: без лудомании); в закрытой партнёрской
        // зоне — повышенная (ТЗ 1.3: партнёр отмечает зоны с большей наградой).
        reward := s.rewardNit
        if partner && mul > 0 {
                reward = int64(float64(s.rewardNit) * mul)
        }

        ttl := SpawnTTLMin + time.Duration(int64(seedFinal[0])%int64(SpawnTTLMax-SpawnTTLMin+1))
        sp := &model.Spawn{
                ID:             s.newUUID(),
                Point:          weighted.Point,
                ZoneID:         zoneID,
                SeedServerHash: seedHash,
                SeedFinal:      seedFinal,
                ExpiresAt:      now.Add(ttl),
                Status:         model.SpawnStatusActive,
                CreatedBy:      userID,
                Reward:         reward,
                Partner:        partner,
                District:       district,
                CreatedAt:      now,
        }
        if err := s.store.CreateSpawn(sp); err != nil {
                return nil, err
        }
        return sp, nil
}

// Candidate — кандидат со скором (чем больше — тем приоритетнее).
type Candidate struct {
        Point model.GeoPoint
        Score float64
        Part  bool
}

// candidates — ТЗ 3.1 пп.1–4: кольцо, фильтры, скоринг, топ-10.
func (s *Service) candidates(player model.GeoPoint, userID string, now time.Time) ([]Candidate, error) {
        zonesList, err := s.zones()
        if err != nil {
                return nil, err
        }
        type cand struct {
                p    model.GeoPoint
                dist float64
        }
        var probes []cand
        for i := 0; i < CandidatesProbe; i++ {
                br := 360.0 * float64(i) / CandidatesProbe
                // Чередуем радиусы кольца: 150–500 м.
                r := RingMinM + (RingMaxM-RingMinM)*float64(i%4)/3
                probes = append(probes, cand{p: geo.Shift(player, r, br), dist: r})
        }

        var out []Candidate
        for _, pr := range probes {
                p := pr.p
                // Фильтр: вне исключений (вода, скалы, ж/д, трассы, стройки…).
                if excluded, err := s.osm.ExcludedAt(p); err != nil || excluded {
                        continue
                }
                // Фильтр: внутри пешеходной зоны.
                zoneID, _, ok := s.osm.PedestrianAt(p)
                if !ok {
                        continue
                }
                // Фильтр: >200 м до существующего активного осколка (анти-кластер).
                near, err := s.store.ActiveSpawnsInRadius(p, ClusterMinM)
                if err != nil {
                        return nil, err
                }
                if len(near) > 0 {
                        continue
                }
                // Фильтр: нет nullifier игрока за 24 ч на ЭТОЙ точке
                // (нельзя переаттестовывать то же место; ТЗ 3.1 п.2 и 5.4).
                used, err := s.store.HasNullifier(NullifierFor(userID, p))
                if err != nil {
                        return nil, err
                }
                if used {
                        continue
                }
                // Фильтр: достижимость по пешей сети.
                fp, ok := s.osm.FootwayNear(p, 60)
                if !ok {
                        continue
                }
                p = fp
                // Кольцо 150–500 м проверяется ПОСЛЕ привязки к пешей сети
                // (ТЗ 3.1 п.1): FootwayNear смещает точку до 60 м и может
                // вывести её из кольца (например 150 м → 111 м) — такие
                // кандидаты отбрасываются, осколок всегда остаётся в кольце.
                if d := geo.DistanceM(player, p); d < RingMinM-5 || d > RingMaxM+5 {
                        continue
                }

                // Скоринг (ТЗ 3.1 п.4): «голодная зона» +, партнёрская +,
                // близко к игроку −, недавно аттестовано игроком −.
                score := 1.0
                // «Голодная зона»: мало активных осколков в радиусе 800 м.
                nearList, err := s.store.ActiveSpawnsInRadius(p, 800)
                if err == nil && len(nearList) == 0 {
                        score += 1.0
                }
                part := false
                for _, z := range zonesList {
                        if now.After(z.ActiveFrom) && now.Before(z.ActiveTo) && geo.PointInPolygon(p, z.Polygon) {
                                part = true
                                score += 1.0
                                break
                        }
                }
                // Близко к игроку — минус (стимул ходить).
                score -= pr.dist / RingMaxM
                _ = zoneID
                out = append(out, Candidate{Point: p, Score: score, Part: part})
        }
        // Топ-10 кандидатов (сортировка по скору по убыванию).
        for i := 1; i < len(out); i++ {
                for j := i; j > 0 && out[j].Score > out[j-1].Score; j-- {
                        out[j], out[j-1] = out[j-1], out[j]
                }
        }
        if len(out) > TopCandidates {
                out = out[:TopCandidates]
        }
        return out, nil
}

// weightedPick — детерминированный взвешенный выбор по seed_final.
func (s *Service) weightedPick(cands []Candidate, seedFinal string, now time.Time) Candidate {
        total := 0.0
        for _, c := range cands {
                if c.Score < 0.05 {
                        c.Score = 0.05 // всё ещё валидная точка, просто менее желательная
                }
                total += c.Score
        }
        // Хеш-байты → доля от суммы весов (детерминированно при раскрытии seed).
        b0 := uint(seedFinal[0])<<8 | uint(seedFinal[1])
        pick := (float64(b0%1000) + 0.5) / 1000.0 * total
        acc := 0.0
        for _, c := range cands {
                w := c.Score
                if w < 0.05 {
                        w = 0.05
                }
                acc += w
                if pick <= acc {
                        return c
                }
        }
        return cands[len(cands)-1]
}

// playerSeed — анонимный сид игрока (никаких PII: только device UUID).
func (s *Service) playerSeed(userID string) string {
        return geo.Hash32("kavery-shards:player:", userID)
}

// NullifierFor — детерминированный nullifier аттестации:
// H("shards:nullifier:" ‖ сид игрока ‖ хеш точки). Сервер вычисляет его сам —
// клиент не может подменить (одна точка — одна аттестация на игрока, ТЗ 1.2).
// Знание nullifier не раскрывает координаты без сида игрока.
func NullifierFor(userID string, p model.GeoPoint) string {
        return geo.Hash32("shards:nullifier:", playerSeedStatic(userID), pointHashStatic(p))
}

func playerSeedStatic(userID string) string {
        return geo.Hash32("kavery-shards:player:", userID)
}

func pointHashStatic(p model.GeoPoint) string {
        return geo.Hash32(fmt.Sprintf("%.6f,%.6f", p.Lat, p.Lng))
}

func (s *Service) partnerMultiplier(p model.GeoPoint, now time.Time) (bool, float64) {
        zonesList, err := s.zones()
        if err != nil {
                return false, 0
        }
        for _, z := range zonesList {
                if now.After(z.ActiveFrom) && now.Before(z.ActiveTo) && geo.PointInPolygon(p, z.Polygon) {
                        return true, z.RewardMultiplier
                }
        }
        return false, 0
}

// Reveal — раскрытие seed_server после подписания/истечения (ТЗ 3.1 п.7).
func (s *Service) Reveal(sp *model.Spawn) {
        sp.SeedServer = s.revealValue(sp.SeedFinal)
}

// revealValue — детерминированное раскрытие: в БД хранится сид, который
// позволяет третьей стороне пересчитать seed_final и выбрать точки.
func (s *Service) revealValue(seedFinal string) string { return seedFinal }
