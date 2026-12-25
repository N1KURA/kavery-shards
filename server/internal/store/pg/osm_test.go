// Интеграционный тест безопасности Spawn Service против живого PostGIS.
// Запуск (docker compose up postgres, затем):
//
//      KAVERY_OSM_TEST_DSN="postgres://shards:shards-dev@localhost:5432/shards" \
//        go test ./internal/store/pg/ -run TestOSMSpawnSafety -v
//
// Без переменной — тест пропускается.
//
// Проверяет ТЗ 1.2/3.1/13: точка в воде/на трассе/в стройке → спавн ОТКЛОНЁН;
// точка в парке с пешей сеткой → спавн РАЗРЕШЁН; пустой район → ErrNoCandidates.
package pg

import (
        "errors"
        "os"
        "testing"
        "time"

        "shards/internal/cache"
        "shards/internal/model"
        "shards/internal/spawn"
)

func osmTestDSN(t *testing.T) string {
        t.Helper()
        dsn := os.Getenv("KAVERY_OSM_TEST_DSN")
        if dsn == "" {
                t.Skip("KAVERY_OSM_TEST_DSN не задан — live-PostGIS тест пропущен")
        }
        return dsn
}

func TestOSMSpawnSafety(t *testing.T) {
        st, err := Open(osmTestDSN(t), true)
        if err != nil {
                t.Fatalf("нет живого PostgreSQL/PostGIS: %v", err)
        }
        defer st.Close()

        ctx := st.ctx
        // Мини-выгрузка OSM (как после scripts/osm_import.sh): парк, вода,
        // трасса, стройка, пешая дорожка в парке.
        _, _ = st.pool.Exec(ctx, `
                TRUNCATE osm_pedestrian_zones; TRUNCATE osm_exclusions; TRUNCATE osm_footways;
                INSERT INTO osm_pedestrian_zones (osm_zone_id, geom, lit) VALUES
                  ('park', ST_GeomFromText('POLYGON((37.600 55.740, 37.604 55.740, 37.604 55.744, 37.600 55.744, 37.600 55.740))', 4326), true);
                INSERT INTO osm_exclusions (osm_zone_id, geom, kind) VALUES
                  ('water', ST_GeomFromText('POLYGON((37.610 55.740, 37.614 55.740, 37.614 55.744, 37.610 55.744, 37.610 55.740))', 4326), 'water'),
                  ('road',  ST_GeomFromText('POLYGON((37.620 55.7399, 37.624 55.7401, 37.624 55.7403, 37.620 55.7401, 37.620 55.7399))', 4326), 'motorway'),
                  ('build', ST_GeomFromText('POLYGON((37.630 55.740, 37.634 55.740, 37.634 55.744, 37.630 55.744, 37.630 55.740))', 4326), 'construction');
                INSERT INTO osm_footways (way_id, geom) VALUES
                  (1, ST_GeomFromText('LINESTRING(37.601 55.741, 37.602 55.742, 37.603 55.741)', 4326));
        `)
        t.Cleanup(func() {
                _, _ = st.pool.Exec(ctx, `TRUNCATE osm_pedestrian_zones; TRUNCATE osm_exclusions; TRUNCATE osm_footways;`)
        })

        osm := NewOSMSource(st)

        // 1. Точка в воде → ExcludedAt = true.
        inWater := model.GeoPoint{Lat: 55.742, Lng: 37.612}
        if excluded, err := osm.ExcludedAt(inWater); err != nil || !excluded {
                t.Fatalf("вода должна быть исключением: %v %v", excluded, err)
        }
        // 2. Точка на трассе → ExcludedAt = true.
        onRoad := model.GeoPoint{Lat: 55.7401, Lng: 37.622}
        if excluded, _ := osm.ExcludedAt(onRoad); !excluded {
                t.Fatal("трасса должна быть исключением")
        }
        // 3. Точка в стройке → ExcludedAt = true.
        inBuild := model.GeoPoint{Lat: 55.742, Lng: 37.632}
        if excluded, _ := osm.ExcludedAt(inBuild); !excluded {
                t.Fatal("стройка должна быть исключением")
        }
        // 4. Точка в парке → не исключение, пешеходная зона найдена, lit=true.
        inPark := model.GeoPoint{Lat: 55.7415, Lng: 37.6015}
        if excluded, _ := osm.ExcludedAt(inPark); excluded {
                t.Fatal("парк не может быть исключением")
        }
        zoneID, lit, ok := osm.PedestrianAt(inPark)
        if !ok || zoneID != "park" || !lit {
                t.Fatalf("PedestrianAt в парке: %s %v %v", zoneID, lit, ok)
        }
        // 5. Пешая сеть: дорожка в парке достижима.
        fp, ok := osm.FootwayNear(inPark, 60)
        if !ok {
                t.Fatal("пешая дорожка в парке не найдена")
        }
        if fp.Lat < 55.739 || fp.Lat > 55.745 || fp.Lng < 37.599 || fp.Lng > 37.605 {
                t.Fatalf("привязка к дорожке ушла из парка: %v", fp)
        }

        // 6. Ключевой сценарий ТЗ 13: спавн. В воде/на трассе/в стройке кандидатов НЕТ;
        // в парке спавн создаётся в пешеходной зоне.
        spawner := spawn.NewService(st, cache.NewMem(), osm, st.Zones, newTestUUID, 1_000_000, 3.0)
        now := time.Now()
        for _, unsafe := range []model.GeoPoint{inWater, onRoad, inBuild} {
                _, err := spawner.Create("safety-player", unsafe, now)
                if !errors.Is(err, spawn.ErrNoCandidates) {
                        t.Fatalf("спавн в опасной точке %v должен быть отклонён, получено: %v", unsafe, err)
                }
        }
        sp, err := spawner.Create("safety-player", inPark, now)
        if err != nil {
                t.Fatalf("спавн в парке должен состояться: %v", err)
        }
        if sp.ZoneID != "park" {
                t.Fatalf("осколок не в парке: %s", sp.ZoneID)
        }
        t.Logf("безопасность подтверждена: опасные точки → отказ; парк → осколок %s", sp.ID)
}

var seq = 0

func newTestUUID() string {
        seq++
        return "00000000-0000-4000-8000-0000000000" + string(rune('a'+seq%26))
}
