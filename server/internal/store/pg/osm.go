package pg

import (
        "errors"

        "github.com/jackc/pgx/v5"

        "shards/internal/model"
)

// OSMSource — реализация spawn.OSMSource поверх PostGIS (ТЗ 1.2, 3.1, 5).
// Критерий безопасности ТЗ 13: «нет данных OSM — нет спавна»: если точка не
// попадает ни в одну пешеходную зону osm_pedestrian_zones, спавна не будет.
//
// Запросы:
//   - PedestrianAt:  ST_Contains по osm_pedestrian_zones (парки, площади,
//     pedestrian-улицы из scripts/osm_import.sh);
//   - ExcludedAt:    ST_Intersects по osm_exclusions (вода, ж/д, трассы,
//     стройки, промзоны, частные, военные — ТЗ 1.2);
//   - FootwayNear:   ближайшая точка пешей сети (osm_footways) в радиусе
//     maxWalkM: KNN-оператор geom <-> точка + ST_ClosestPoint на самой линии.
type OSMSource struct {
        store *Store
}

// NewOSMSource — источник OSM-данных для Spawn Service (pg-режим).
func NewOSMSource(s *Store) *OSMSource { return &OSMSource{store: s} }

// PedestrianAt — внутри ли точка пешеходной зоны OSM.
// Возвращает osm_zone_id и lit (osm lit=yes — для ночного режима, ТЗ 4.3).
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
                return "", false, false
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
