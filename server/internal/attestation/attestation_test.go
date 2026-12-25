package attestation

import (
        "strings"
        "testing"
        "time"

        "shards/internal/cache"
        "shards/internal/model"
        "shards/internal/spawn"
        "shards/internal/store/mem"
)

// capturePublisher — фиксирует события для проверки ТЗ 3.6.
type capturePublisher struct{ events []string }

func (c *capturePublisher) PublishBalanceUpdate(userID string, balance int64) {
        c.events = append(c.events, "balance:update")
}
func (c *capturePublisher) PublishSpawnClaimed(spawnID string) {
        c.events = append(c.events, "spawn:claimed")
}

// newHarness — сервис на mem-хранилище с тестовым парком.
func newHarness(t *testing.T) (*Service, *mem.Store, *capturePublisher, model.GeoPoint) { // ensureUser ниже
        t.Helper()
        center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
        st := mem.New()
        osm := &testOSM{center: center}
        spawner := spawn.NewService(st, cache.NewMem(), osm, st.Zones, testUUID, 1_000_000, 3.0)
        pub := &capturePublisher{}
        svc := NewService(st, cache.NewMem(), memDeviceVerifier{}, pub, testUUID)
        sp, err := spawner.Create("player-1", center, time.Now())
        if err != nil {
                t.Fatalf("спавн: %v", err)
        }
        return svc, st, pub, sp.Point
}

// ensureUser — игрок в хранилище (Submit требует существующий профиль).
func ensureUser(t *testing.T, st *mem.Store, id string) {
        t.Helper()
        if err := st.CreateUser(&model.User{ID: id, DeviceID: "dev-" + id, Reputation: 100, Settings: model.UserSettings{RadarRadiusM: 300}}); err != nil {
                t.Fatalf("создание игрока %s: %v", id, err)
        }
}

type testOSM struct{ center model.GeoPoint }

func (o *testOSM) PedestrianAt(p model.GeoPoint) (string, bool, bool) {
        lat, lng := o.center.Lat, o.center.Lng
        in := p.Lat <= lat+0.005 && p.Lat >= lat-0.005 && p.Lng <= lng+0.005 && p.Lng >= lng-0.005
        if in {
                return "test-park", true, true
        }
        return "", false, false
}
func (o *testOSM) ExcludedAt(model.GeoPoint) (bool, error) { return false, nil }
func (o *testOSM) FootwayNear(p model.GeoPoint, _ float64) (model.GeoPoint, bool) {
        return p, true
}

type memDeviceVerifier struct{}

func (memDeviceVerifier) Verify(token string) error {
        if len(token) < 16 {
                return errShort
        }
        return nil
}

var errShort = errStr("short")

type errStr string

func (e errStr) Error() string { return string(e) }

var seq = 0

func testUUID() string {
        seq++
        return "00000000-0000-4000-8000-0000000000" + string(rune('a'+seq%26))
}

// goodTrace — трасса «пешком к точке»: 6 точек, шаг ~1 м/с, живые датчики.
func goodTrace(to model.GeoPoint) []model.SensorSample {
        var out []model.SensorSample
        start := model.GeoPoint{Lat: to.Lat - 0.00008, Lng: to.Lng} // ~9 м, ~1.8 м/с
        for i := 0; i < 6; i++ {
                k := float64(i) / 5
                out = append(out, model.SensorSample{
                        T:       float64(i),
                        Lat:     start.Lat + (to.Lat-start.Lat)*k,
                        Lng:     start.Lng + (to.Lng-start.Lng)*k,
                        AccM:    9.8,
                        GyroM:   0.02,
                        MagM:    48.0,
                        Heading: 5.0 + float64(i)*2.0, // живой курс: не «слишком гладкая» (ТЗ 3.5)
                })
        }
        return out
}

func validRequest(sp *model.Spawn, now time.Time) Request {
        return Request{
                SpawnID:           sp.ID,
                Timestamp:         now.UnixMilli(),
                Point:             sp.Point,
                DeviceAttestation: strings.Repeat("a", 32),
                SensorTrace:       goodTrace(sp.Point),
        }
}

func TestSubmitHappyPath(t *testing.T) {
        svc, st, pub, _ := newHarness(t)
        ensureUser(t, st, "player-1")
        // Спавн создаётся в харнессе; получим его из стора.
        spawns, _ := st.ActiveSpawnsInRadius(model.GeoPoint{Lat: 55.75, Lng: 37.61}, 1000)
        if len(spawns) == 0 {
                t.Fatal("нет осколка")
        }
        now := time.Now()
        res, err := svc.Submit("player-1", validRequest(spawns[0], now), "127.0.0.1", 1)
        if err != nil {
                t.Fatalf("Submit: %v", err)
        }
        if !res.Accepted || res.Reward != 1_000_000 {
                t.Fatalf("результат: %+v", res)
        }
        u, _ := st.UserByID("player-1")
        if u.Balance != 1_000_000 {
                t.Fatalf("баланс: %d", u.Balance)
        }
        if len(pub.events) != 2 { // balance:update + spawn:claimed (ТЗ 3.2)
                t.Fatalf("события: %v", pub.events)
        }
        a := res.Attestation
        if a.Status != model.AttStatusPending || a.Nullifier == "" {
                t.Fatalf("аттестация: %+v", a)
        }
}

func TestSubmitOrderedFailures(t *testing.T) {
        svc, st, _, _ := newHarness(t)
        ensureUser(t, st, "player-1")
        spawns, _ := st.ActiveSpawnsInRadius(model.GeoPoint{Lat: 55.75, Lng: 37.61}, 1000)
        sp := spawns[0]
        now := time.Now()

        // Порядок ТЗ 3.2: 1) осколок не активен.
        inactive := *sp
        inactive.Status = model.SpawnStatusExpired
        _ = inactive
        // (статус проверяем через уже claimed: после первого успеха)

        // Сначала — слишком далеко (>30 м, п.3).
        far := validRequest(sp, now)
        far.Point = model.GeoPoint{Lat: sp.Point.Lat + 0.002, Lng: sp.Point.Lng} // ~222 м
        if _, err := svc.Submit("player-1", far, "ip", 1); err != ErrTooFar {
                t.Fatalf("ожидался ErrTooFar, получено: %v", err)
        }

        // sensor_trace короче 3 точек (п.5).
        bad := validRequest(sp, now)
        bad.SensorTrace = bad.SensorTrace[:2]
        if _, err := svc.Submit("player-1", bad, "ip", 1); err != ErrSensorTrace {
                t.Fatalf("ожидался ErrSensorTrace, получено: %v", err)
        }

        // Разрыв трассы: 10 м/с (п.5: dist ≤ 2 м/с × dt).
        jump := validRequest(sp, now)
        jump.SensorTrace[2].Lat += 0.001 // ~111 м за 1 с
        if _, err := svc.Submit("player-1", jump, "ip", 1); err != ErrSensorTrace {
                t.Fatalf("ожидался ErrSensorTrace (разрыв), получено: %v", err)
        }

        // device attestation невалиден (п.4).
        noAtt := validRequest(sp, now)
        noAtt.DeviceAttestation = "short"
        if _, err := svc.Submit("player-1", noAtt, "ip", 1); err != ErrDeviceAtt {
                t.Fatalf("ожидался ErrDeviceAtt, получено: %v", err)
        }

        // timestamp вне TTL (п.2).
        stale := validRequest(sp, now)
        stale.Timestamp = sp.CreatedAt.Add(-time.Hour).UnixMilli()
        if _, err := svc.Submit("player-1", stale, "ip", 1); err != ErrTimestamp {
                t.Fatalf("ожидался ErrTimestamp, получено: %v", err)
        }

        // Неизвестный осколок (п.1).
        unknown := validRequest(sp, now)
        unknown.SpawnID = "00000000-0000-4000-8000-ffffffffffff"
        if _, err := svc.Submit("player-1", unknown, "ip", 1); err != ErrSpawnNotFound {
                t.Fatalf("ожидался ErrSpawnNotFound, получено: %v", err)
        }

        // Успех: nullifier от сервера, второй успех того же игрока невозможен
        // без нового осколка (уникальность nullifier, п.6).
        res, err := svc.Submit("player-1", validRequest(sp, now), "ip", 1)
        if err != nil {
                t.Fatalf("успех не прошёл: %v", err)
        }
        // Тот же nullifier → отклонение (двойная подпись той же точки).
        dup := validRequest(sp, now)
        dup.SpawnID = sp.ID
        // Осколок уже claimed → ErrSpawnNotActive (п.1 идёт раньше nullifier).
        if _, err := svc.Submit("player-1", dup, "ip", 1); err != ErrSpawnNotActive {
                t.Fatalf("ожидался ErrSpawnNotActive, получено: %v", err)
        }
        _ = res
}

func TestRateLimitSixPerHour(t *testing.T) {
        center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
        st := mem.New()
        osm := &testOSM{center: center}
        spawner := spawn.NewService(st, cache.NewMem(), osm, st.Zones, testUUID, 1_000_000, 3.0)
        svc := NewService(st, cache.NewMem(), memDeviceVerifier{}, nil, testUUID)
        ensureUser(t, st, "p-ratelimit")
        now := time.Now()

        // 6 успешных аттестаций на 6 разных осколках; 7-я — лимит (ТЗ 3.2 п.7).
        // Осколок перед следующей итерацией claimed → анти-кластер не мешает.
        ok := 0
        // Таймстемп аттестации разносим на 2 мин: скорость «перемещения» между
        // осколками ниже v_max, анти-фрод не срабатывает — проверяем ТОЛЬКО лимит.
        lastTs := now.Add(-2 * time.Minute)
        for i := 0; i < RatePerHour+1; i++ {
                sp, err := spawner.Create("p-ratelimit", center, now.Add(time.Duration(i)*time.Second))
                if err != nil {
                        continue
                }
                ts := lastTs.Add(2 * time.Minute)
                if ts.After(sp.ExpiresAt) {
                        ts = sp.ExpiresAt
                }
                lastTs = ts
                req := validRequest(sp, sp.CreatedAt)
                req.Timestamp = ts.UnixMilli()
                _, err = svc.Submit("p-ratelimit", req, "ip", 1)
                if err == nil {
                        ok++
                        continue
                }
                if err == ErrRateLimited && i == RatePerHour {
                        return // 7-й отклонён лимитом — как в ТЗ 3.2 п.7
                }
                t.Fatalf("спавн %d: неожиданная ошибка %v", i, err)
        }
        t.Fatalf("лимит не сработал: успешных %d", ok)
}

func TestShadowBanAfterThreeFlags(t *testing.T) {
        center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
        st := mem.New()
        osm := &testOSM{center: center}
        spawner := spawn.NewService(st, cache.NewMem(), osm, st.Zones, testUUID, 1_000_000, 3.0)
        svc := NewService(st, cache.NewMem(), memDeviceVerifier{}, nil, testUUID)
        ensureUser(t, st, "p-fraud")
        now := time.Now()

        // Три аттестации «телепортом»: точки осколков на разных концах парка
        // (~700–1500 м) при dt = 10 с → скорость ≫ 25 м/с → флаг телепортации
        // за каждую (ТЗ 3.5); ≥3 флагов → теневой бан.
        corners := []model.GeoPoint{
                {Lat: center.Lat - 0.004, Lng: center.Lng - 0.004},
                {Lat: center.Lat + 0.004, Lng: center.Lng + 0.004},
                {Lat: center.Lat - 0.004, Lng: center.Lng + 0.004},
                {Lat: center.Lat + 0.004, Lng: center.Lng - 0.004},
                {Lat: center.Lat - 0.003, Lng: center.Lng - 0.003},
        }
        // Флаг «телепортация» копится за каждую быструю подачу (первая — без
        // предыдущей точки); ≥3 флагов → теневой бан (ТЗ 3.5).
        for i := 0; i < 5; i++ {
                sp, err := spawner.Create("p-fraud", corners[i], now.Add(time.Duration(i)*10*time.Second))
                if err != nil {
                        t.Fatalf("спавн %d: %v", i, err)
                }
                req := validRequest(sp, sp.CreatedAt)
                req.Timestamp = sp.CreatedAt.Add(5 * time.Second).UnixMilli()
                _, err = svc.Submit("p-fraud", req, "ip", 1)
                if err == ErrShadowBanned {
                        break // флагов уже ≥3 — бан сработал раньше третьей подачи (ТЗ 3.5)
                }
                if err != nil && err != ErrFraudScore {
                        t.Fatalf("аттестация %d: %v", i, err)
                }
        }
        u, _ := st.UserByID("p-fraud")
        if !u.ShadowBan {
                t.Fatalf("теневой бан не сработал, флаги: %v", u.Flags)
        }
        // После бана аттестации не принимаются (ТЗ 3.5).
        sp, err := spawner.Create("p-fraud", corners[0], now)
        if err != nil {
                t.Fatal(err)
        }
        if _, err := svc.Submit("p-fraud", validRequest(sp, sp.CreatedAt), "ip", 1); err != ErrShadowBanned {
                t.Fatalf("ожидался ErrShadowBanned, получено: %v", err)
        }
}
