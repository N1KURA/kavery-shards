package pg

import (
        "errors"
        "fmt"

        "github.com/jackc/pgx/v5"

        "shards/internal/model"
)

// footOnLineM — точка считается «на пешей инфраструктуре», если до ближайшей
// пешей линии OSM не дальше этого (тротуары/дорожки — тоже пешеходные зоны,
// ТЗ 1.2). Консервативно: не дальше полторы корпуса телефона.
const footOnLineM = 15.0

// Preparer — источник, умеющий подтягивать выгрузку OSM вокруг точки игрока
// (динамический osmfetch: Overpass по bbox вокруг игрока, кэш в PostGIS).
// Ошибка Prepare = «данных OSM для точки нет» → спавн запрещён (fail-closed,
// ТЗ 13); Spawn Service трактует её как ErrNoCandidates.
type Preparer interface {
        Prepare(p model.GeoPoint) error
}

// OSMSource — реализация spawn.OSMSource поверх PostGIS (ТЗ 1.2, 3.1, 5).
// Критерий безопасности ТЗ 13: «нет данных OSM — нет спавна»: если точка не
// попадает ни в одну пешеходную зону osm_pedestrian_zones и не лежит на пешей
// линии osm_footways, спавна не будет.
//
// Запросы:
//   - PedestrianAt:  ST_Contains по osm_pedestrian_zones (парки, площади,
//     скверы) либо пешая линия ближе footOnLineM (osm_footways — тротуары,
//     дорожки);
//   - ExcludedAt:    ST_Intersects по osm_exclusions (вода, ж/д, трассы,
//     стройки, промзоны, частные, военные — ТЗ 1.2);
//   - FootwayNear:   ближайшая точка пешей сети (osm_footways), ≤ maxWalkM м:
//     KNN-оператор geom <-> точка + ST_ClosestPoint на самой линии.
//
// Заполнение osm_* таблиц: динамический osmfetch (Overpass по bbox вокруг
// GPS игрока, через SetPreparer) либо разовый scripts/osm_import.sh.
type OSMSource struct {
        store *Store
        prep  Preparer
}

// NewOSMSource — источник OSM-данных для Spawn Service (pg-режим).
func NewOSMSource(s *Store) *OSMSource { return &OSMSource{store: s} }

// SetPreparer — подключить динамический источник (osmfetch.Fetcher).
func (o *OSMSource) SetPreparer(p Preparer) { o.prep = p }

// Prepare — подготовка данных вокруг точки игрока (динамическая выгрузка).
// Без preparer (например, в тестах с фиксированной мини-выгрузкой) — no-op.
func (o *OSMSource) Prepare(p model.GeoPoint) error {
        if o.prep == nil {
                return nil
        }
        return o.prep.Prepare(p)
}

// PedestrianAt — внутри ли точка пешеходной зоны OSM (полигон) или на пешей
// линии (тротуар/дорожка). Возвращает osm_zone_id и lit (osm lit=yes — для
// ночного режима, ТЗ 4.3).
func (o *OSMSource) PedestrianAt(p model.GeoPoint) (string, bool, bool) {
        var zoneID string
        var lit *bool
        err := o.store.pool.QueryRow(o.store.ctx, `
                SELECT osm_zone_id, lit
                FROM osm_pedestrian_zones
                WHERE ST_Contains(geom, ST_SetSRID(ST_MakePoint($1, $2), 4326))
                ORDER BY ST_Area(geom) ASC -- самая маленькая зона: приоритет точным контурам
                LIMIT 1`, p.Lng, p.Lat).Scan(&zoneID, &lit)
        if errors.Is(err, pgx.ErrNoRows) {
                // Не в полигоне — возможно, на пешей линии (тротуар, дорожка).
                var wayID int64
                err2 := o.store.pool.QueryRow(o.store.ctx, `
                        SELECT way_id
                        FROM osm_footways
                        WHERE ST_DWithin(geom::geography,
                                         ST_SetSRID(ST_MakePoint($1, $2), 4326)::geography, $3)
                        ORDER BY geom <-> ST_SetSRID(ST_MakePoint($1, $2), 4326)
                        LIMIT 1`, p.Lng, p.Lat, footOnLineM).Scan(&wayID)
                if err2 != nil {
                        return "", false, false
                }
                return fmt.Sprintf("footway/%d", wayID), false, true
        }
        if err != nil {
                return "", false, false
        }
        if lit == nil {
                return zoneID, false, true
        }
        return zoneID, *lit, true
}

// ExcludedAt — внутри ли точка исключения (вода/ж/д/трасса/стройка/…).
// Ошибка БД трактуется как «исключено» (fail-safe, ТЗ 1.2: безопасность прежде спавна).
func (o *OSMSource) ExcludedAt(p model.GeoPoint) (bool, error) {
        var kind string
        err := o.store.pool.QueryRow(o.store.ctx, `
                SELECT kind
                FROM osm_exclusions
                WHERE ST_Intersects(geom, ST_SetSRID(ST_MakePoint($1, $2), 4326))
                LIMIT 1`, p.Lng, p.Lat).Scan(&kind)
        if errors.Is(err, pgx.ErrNoRows) {
                return false, nil
        }
        if err != nil {
                return true, err
        }
        return true, nil
}

// FootwayNear — ближайшая достижимая пешая точка в радиусе maxWalkM.
// KNN geom <-> точка находит линию, ST_ClosestPoint — точку на ней.
func (o *OSMSource) FootwayNear(p model.GeoPoint, maxWalkM float64) (model.GeoPoint, bool) {
        var lat, lng float64
        err := o.store.pool.QueryRow(o.store.ctx, `
                WITH pt AS (
                        SELECT ST_SetSRID(ST_MakePoint($1, $2), 4326) AS g
                )
                SELECT ST_X(f.g), ST_Y(f.g)
                FROM (
                        SELECT ST_ClosestPoint(w.geom, pt.g) AS g
                        FROM osm_footways w, pt
                        WHERE ST_DWithin(w.geom::geography, pt.g::geography, $3)
                        ORDER BY w.geom <-> pt.g
                        LIMIT 1
                ) f`, p.Lng, p.Lat, maxWalkM).Scan(&lng, &lat)
        if err != nil {
                return model.GeoPoint{}, false
        }
        return model.GeoPoint{Lat: lat, Lng: lng}, true
}
