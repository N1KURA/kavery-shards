package spawn

import (
	"errors"
	"testing"
	"time"

	"shards/internal/geo"
	"shards/internal/model"
	"shards/internal/store/mem"
)

// Тестовый парк: квадрат ±0.005° вокруг центра, пешая сетка внутри.
func demoOSM(center model.GeoPoint) *OSMChecker {
	lat, lng := center.Lat, center.Lng
	osm := &OSMChecker{
		PedZones: []OSMZone{{
			ID: "test-park",
			Polygon: []model.GeoPoint{
				{Lat: lat + 0.005, Lng: lng - 0.005},
				{Lat: lat + 0.005, Lng: lng + 0.005},
				{Lat: lat - 0.005, Lng: lng + 0.005},
				{Lat: lat - 0.005, Lng: lng - 0.005},
			},
			Lit: true,
		}},
		Exclusions: []OSMZone{{
			ID: "test-road",
			Polygon: []model.GeoPoint{
				{Lat: lat + 0.009, Lng: lng - 0.006},
				{Lat: lat + 0.009, Lng: lng + 0.006},
				{Lat: lat + 0.008, Lng: lng + 0.006},
				{Lat: lat + 0.008, Lng: lng - 0.006},
			},
		}},
	}
	for i := 0; i <= 10; i++ {
		for j := 0; j <= 10; j++ {
			osm.FootPoints = append(osm.FootPoints, model.GeoPoint{
				Lat: lat - 0.005 + 0.001*float64(i),
				Lng: lng - 0.005 + 0.001*float64(j),
			})
		}
	}
	return osm
}

func newTestService(t *testing.T, center model.GeoPoint) (*Service, *mem.Store, *OSMChecker) {
	t.Helper()
	st := mem.New()
	osm := demoOSM(center)
	svc := NewService(st, memCache{}, osm, st.Zones, testUUID, 1_000_000, 3.0)
	return svc, st, osm
}

type memCache struct{}

func (memCache) Close() error                                                      { return nil }
func (memCache) RememberNullifier(string) (bool, error)                            { return true, nil }
func (memCache) HeatmapTouch(string, model.GeoPoint) error                         { return nil }
func (memCache) RateIncr(string, time.Duration) (int64, error)                     { return 1, nil }
func (memCache) RememberLocation(string, model.GeoPoint, float64, time.Time) error { return nil }
func (memCache) LastLocation(string) (model.GeoPoint, float64, time.Time, bool) {
	return model.GeoPoint{}, 0, time.Time{}, false
}

var uuidSeq = 0

func testUUID() string {
	uuidSeq++
	return "00000000-0000-4000-8000-0000000000" + string(rune('a'+uuidSeq%26))
}

func TestCreateSpawnHappyPath(t *testing.T) {
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	svc, _, _ := newTestService(t, center)
	now := time.Now()
	sp, err := svc.Create("player-1", center, now)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if sp.Status != model.SpawnStatusActive {
		t.Fatalf("статус: %s", sp.Status)
	}
	if sp.SeedServerHash == "" || len(sp.SeedServerHash) != 64 {
		t.Fatal("seed_server_hash обязателен (commit-reveal)")
	}
	if sp.Reward != 1_000_000 {
		t.Fatalf("награда: %d", sp.Reward)
	}
	// Осколок в кольце 150–500 м (ТЗ 3.1 п.1).
	d := geo.DistanceM(center, sp.Point)
	if d < RingMinM-5 || d > RingMaxM+5 {
		t.Fatalf("осколок вне кольца 150–500 м: %.0f м", d)
	}
	// TTL 10–15 минут.
	if sp.ExpiresAt.Before(now.Add(SpawnTTLMin)) || sp.ExpiresAt.After(now.Add(SpawnTTLMax).Add(time.Second)) {
		t.Fatalf("TTL вне окна: %v", sp.ExpiresAt.Sub(now))
	}
}

func TestCreateSpawnLimits(t *testing.T) {
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	svc, _, _ := newTestService(t, center)
	now := time.Now()

	// Лимит ≤1 активного осколка на игрока (ТЗ античит п.4.3).
	for i := 0; i < MaxActivePerUsr; i++ {
		if _, err := svc.Create("p1", center, now); err != nil {
			t.Fatalf("спавн %d: %v", i+1, err)
		}
	}
	if _, err := svc.Create("p1", center, now); !errors.Is(err, ErrTooManyActive) {
		t.Fatalf("ожидался ErrTooManyActive, получено: %v", err)
	}
	// Другой игрок может.
	if _, err := svc.Create("p2", center, now); err != nil {
		t.Fatalf("p2: %v", err)
	}
}

// Cooldown 120 с после claimed/expired до нового спавна (ТЗ п.4.3).
func TestSpawnCooldown(t *testing.T) {
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	svc, st, _ := newTestService(t, center)
	now := time.Now()
	sp, err := svc.Create("p1", center, now)
	if err != nil {
		t.Fatal(err)
	}
	// Осколок истёк: cooldown идёт с момента создания.
	sp.Status = model.SpawnStatusExpired
	if err := st.UpdateSpawn(sp); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Create("p1", center, now.Add(SpawnCooldown-time.Second)); !errors.Is(err, ErrCooldown) {
		t.Fatalf("до конца cooldown ожидался ErrCooldown, получено: %v", err)
	}
	if _, err := svc.Create("p1", center, now.Add(SpawnCooldown+time.Second)); err != nil {
		t.Fatalf("после cooldown спавн должен пройти: %v", err)
	}
}

// Персональный спавн: user_id = владельцу (ТЗ п.4.1).
func TestSpawnPersonalOwner(t *testing.T) {
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	svc, st, _ := newTestService(t, center)
	sp, err := svc.Create("p1", center, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if sp.UserID != "p1" {
		t.Fatalf("user_id: %q", sp.UserID)
	}
	got, err := st.SpawnByID(sp.ID)
	if err != nil || got.UserID != "p1" {
		t.Fatalf("в сторе user_id: %v/%q", err, got.UserID)
	}
}

func TestCommitRevealDeterminism(t *testing.T) {
	// Один и тот же seed_server + seed_player → одна и та же точка
	// (проверяемая третьей стороной после раскрытия, ТЗ 3.1 п.5).
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	svc, _, _ := newTestService(t, center)
	now := time.Now()
	seedServer := "fixed-seed-for-test"
	seedFinal := geo.Hash32(seedServer, "player-determinism")
	cands, err := svc.candidates(center, "player-determinism", now)
	if err != nil {
		t.Fatal(err)
	}
	if len(cands) == 0 {
		t.Fatal("нет кандидатов в тестовом парке")
	}
	p1 := svc.weightedPick(cands, seedFinal, now)
	p2 := svc.weightedPick(cands, seedFinal, now)
	if p1.Point != p2.Point {
		t.Fatal("взвешенный выбор по seed_final недетерминирован")
	}
}

func TestNoCandidatesOutsideZones(t *testing.T) {
	// Игрок в океане: пешеходных зон нет → ErrNoCandidates.
	svc, _, _ := newTestService(t, model.GeoPoint{Lat: 0.0, Lng: 0.0})
	_, err := svc.Create("p1", model.GeoPoint{Lat: 10.0, Lng: 10.0}, time.Now())
	if !errors.Is(err, ErrNoCandidates) {
		t.Fatalf("ожидался ErrNoCandidates, получено: %v", err)
	}
}

func TestRevealAfterClaim(t *testing.T) {
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	svc, _, _ := newTestService(t, center)
	sp, err := svc.Create("p1", center, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	// До раскрытия seed скрыт (ТЗ 3.1 п.7 — раскрытие после подписания).
	if sp.SeedServer != "" {
		t.Fatal("seed_server раскрыт до подписания")
	}
	sp.Status = model.SpawnStatusClaimed
	svc.Reveal(sp)
	if sp.SeedServer == "" {
		t.Fatal("seed_server не раскрыт после подписания")
	}
}

// BasicChecker: глобальный динамический спавн — осколок появляется вокруг
// GPS игрока в ЛЮБОЙ точке мира (memory-режим без OSM-данных, фиксированных
// координат нет; автотесты — единственное место с фиксированными точками).
func TestBasicCheckerGlobalSpawn(t *testing.T) {
	st := mem.New()
	svc := NewService(st, memCache{}, &BasicChecker{}, st.Zones, testUUID, 1_000_000, 3.0)
	players := []model.GeoPoint{
		{Lat: 55.75, Lng: 37.61},   // Москва
		{Lat: 40.71, Lng: -74.01},  // Нью-Йорк
		{Lat: -33.87, Lng: 151.21}, // Сидней
	}
	for i, p := range players {
		userID := "player-basic-" + string(rune('a'+i))
		sp, err := svc.Create(userID, p, time.Now())
		if err != nil {
			t.Fatalf("Create у %v: %v", p, err)
		}
		d := geo.DistanceM(p, sp.Point)
		if d < RingMinM-5 || d > RingMaxM+5 {
			t.Fatalf("осколок вне кольца 150–500 м: %.0f м", d)
		}
	}
}

// Точность GPS при скане сжимает внешний радиус кольца: с acc=30 м
// фактическое расстояние до осколка ≤ 465 м — с учётом ошибки GPS в обе
// стороны реальное расстояние не выходит за 500-метровый радар (полевой
// баг «точка за пределами 500 м»: кольцо считалось от шумного фикса).
func TestSpawnWithinRadarWithAccuracy(t *testing.T) {
	st := mem.New()
	svc := NewService(st, memCache{}, &BasicChecker{}, st.Zones, testUUID, 1_000_000, 3.0)
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	sp, err := svc.Create("player-acc", center, time.Now(), 30)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	d := geo.DistanceM(center, sp.Point)
	if d > RingMaxM-2*30-5 {
		t.Fatalf("осколок за пределами радара с учётом GPS: %.0f м > %.0f м", d, RingMaxM-2*30-5)
	}
	if d < RingMinM-5 {
		t.Fatalf("осколок ближе внутреннего радиуса кольца: %.0f м", d)
	}
}
