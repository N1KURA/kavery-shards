// Package osmfetch — динамический OSM-источник (ТЗ 1.2, 3.1, 13):
// Overpass API по bbox ВОКРУГ GPS ИГРОКА, кэш результатов в PostGIS
// (osm_pedestrian_zones / osm_exclusions / osm_footways / osm_fetches).
//
// Ключевые свойства:
//   - никаких фиксированных координат: bbox строится вокруг точки игрока
//     на каждый скан (кэш покрывает район на OVERPASS_TTL, по умолчанию 7 дней);
//   - если данных OSM для точки нет (Overpass недоступен или заливка не
//     удалась) — ошибка Prepare → Spawn Service возвращает ErrNoCandidates
//     (fail-closed, ТЗ 13: «нет данных OSM — нет спавна»);
//   - логи не содержат координат: только счётчики загруженных объектов и
//     исход запроса (координаты живут только в PostGIS — это данные игры).
package osmfetch

import (
        "context"
        "encoding/json"
        "fmt"
        "io"
        "log"
        "math"
        "net/http"
        "net/url"
        "strconv"
        "strings"
        "sync"
        "time"

        "shards/internal/model"
        "shards/internal/store/pg"
)

// Параметры динамической выгрузки.
const (
        // FetchRadiusM — радиус bbox вокруг игрока (кольцо 500 м + привязка к
        // пешей сети до 60 м + запас на полигон зоны).
        FetchRadiusM = 1000.0
        // CoverageM — игрок считается «покрытым», если не дальше этого от центра
        // свежей выгрузки (bbox 1000 м с запасом перекрывает кольцо 500 м и
        // привязку к footway).
        CoverageM = 700.0
        // PerRequestTimeout — тайм-аут одного запроса к Overpass (полный QL из
        // 16 стейтментов отвечает за 10–16 с — 12 с обрывали рабочие ответы).
        PerRequestTimeout = 25 * time.Second
        // FootOnLineM — точка «на пешей инфраструктуре», если до пешей линии OSM
        // не дальше этого (тротуары/дорожки — тоже пешеходные зоны, ТЗ 1.2).
        FootOnLineM = 15.0
        // DefaultTTL — срок годности выгрузки (env OVERPASS_TTL).
        DefaultTTL = 7 * 24 * time.Hour
)

// DefaultEndpoints — зеркала Overpass (порядок = приоритет). mail.ru первым:
// по ТЗ основной рабочий зеркал (HTTP 200), overpass-api.de периодически
// недоступен (406/отказ TCP), kumi нестабилен (504 при перегрузе).
var DefaultEndpoints = []string{
        "https://maps.mail.ru/osm/tools/overpass/api/interpreter",
        "https://overpass-api.de/api/interpreter",
        "https://overpass.kumi.systems/api/interpreter",
}

// Fetcher — динамический источник OSM-данных с кэшем в PostGIS.
// Реализует pg.Preparer (метод Prepare) — вызывается Spawn Service
// перед выбором кандидатов.
type Fetcher struct {
        endpoints []string
        st        *pg.Store
        ttl       time.Duration
        http      *http.Client

        mu       sync.Mutex
        inflight map[string]chan struct{}
}

// New — endpoints пустые → DefaultEndpoints; ttl ≤ 0 → DefaultTTL.
func New(endpoints []string, st *pg.Store, ttl time.Duration) *Fetcher {
        if len(endpoints) == 0 {
                endpoints = DefaultEndpoints
        }
        if ttl <= 0 {
                ttl = DefaultTTL
        }
        return &Fetcher{
                endpoints: endpoints,
                st:        st,
                ttl:       ttl,
                http:      &http.Client{Timeout: PerRequestTimeout},
                inflight:  map[string]chan struct{}{},
        }
}

// Prepare — убедиться, что вокруг точки игрока есть свежие OSM-данные.
// Ошибка = «данных для точки нет» → спавн запрещён (fail-closed).
func (f *Fetcher) Prepare(p model.GeoPoint) error {
        ctx, cancel := context.WithTimeout(context.Background(), 75*time.Second)
        defer cancel()

        covered, err := f.covered(ctx, p)
        if err != nil {
                return fmt.Errorf("osmfetch: проверка покрытия: %w", err)
        }
        if covered {
                return nil
        }

        // Single-flight по ячейке 0.1°: параллельные сканы ждут одну выгрузку.
        key := cellKey(p)
        f.mu.Lock()
        if ch, ok := f.inflight[key]; ok {
                f.mu.Unlock()
                select {
                case <-ch:
                case <-ctx.Done():
                        return fmt.Errorf("osmfetch: ожидание выгрузки: %w", ctx.Err())
                }
                // Выгрузка соседом завершилась — повторная проверка покрытия.
                covered, err := f.covered(ctx, p)
                if err != nil {
                        return err
                }
                if covered {
                        return nil
                }
                return f.fetch(ctx, p, FetchRadiusM)
        }
        done := make(chan struct{})
        f.inflight[key] = done
        f.mu.Unlock()
        defer func() {
                f.mu.Lock()
                delete(f.inflight, key)
                close(done)
                f.mu.Unlock()
        }()

        return f.fetch(ctx, p, FetchRadiusM)
}

// ImportRegion — разовая выгрузка района (cmd/osmimport, scripts/osm_import.sh):
// предзаполнение кэша перед событием. Координаты передаются ТОЛЬКО аргументами
// оператора — в конфигах и коде их нет.
func (f *Fetcher) ImportRegion(ctx context.Context, p model.GeoPoint, radiusM float64) error {
        if radiusM < FetchRadiusM {
                radiusM = FetchRadiusM
        }
        return f.fetch(ctx, p, radiusM)
}

// covered — есть ли свежая выгрузка, накрывающая точку.
func (f *Fetcher) covered(ctx context.Context, p model.GeoPoint) (bool, error) {
        var ok bool
        err := f.st.Pool().QueryRow(ctx, `
                SELECT EXISTS(
                        SELECT 1 FROM osm_fetches
                        WHERE fetched_at > $1
                          AND ST_DWithin(center::geography,
                                          ST_SetSRID(ST_MakePoint($2,$3),4326)::geography, $4)
                )`,
                time.Now().Add(-f.ttl), p.Lng, p.Lat, CoverageM).Scan(&ok)
        return ok, err
}

// fetch — запрос к Overpass (по списку эндпоинтов до первого успеха),
// разбор и заливка в PostGIS одной транзакцией.
func (f *Fetcher) fetch(ctx context.Context, p model.GeoPoint, radiusM float64) error {
        b := bbox(p, radiusM)
        var lastErr error
        for _, ep := range f.endpoints {
                reply, err := f.query(ctx, ep, b)
                if err != nil {
                        lastErr = err
                        continue
                }
                n, err := f.store(ctx, reply, p, radiusM)
                if err != nil {
                        log.Printf("[osmfetch] заливка в PostGIS не удалась: %v", err)
                        return fmt.Errorf("osmfetch: заливка в PostGIS: %w", err)
                }
                log.Printf("[osmfetch] OSM-данные обновлены: zones=%d footways=%d exclusions=%d",
                        n.zones, n.footways, n.exclusions)
                return nil
        }
        log.Printf("[osmfetch] выгрузка не удалась: все %d зеркала Overpass недоступны: %v",
                len(f.endpoints), lastErr)
        return fmt.Errorf("osmfetch: Overpass недоступен (%d эндпоинта): %v", len(f.endpoints), lastErr)
}

// query — POST data=<QL> с bbox вокруг точки. Возвращает разобранный ответ.
func (f *Fetcher) query(ctx context.Context, endpoint string, b bboxRect) (*overpassReply, error) {
        ql := buildQuery(b)
        form := url.Values{"data": {ql}}
        req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint,
                strings.NewReader(form.Encode()))
        if err != nil {
                return nil, err
        }
        req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
        req.Header.Set("User-Agent", "kavery-shards/1.0 (dynamic spawn cache)")

        resp, err := f.http.Do(req)
        if err != nil {
                return nil, err
        }
        defer resp.Body.Close()
        body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
        if err != nil {
                return nil, err
        }
        if resp.StatusCode != http.StatusOK {
                // Тело не логируем: страницы ошибок Overpass могут эхом содержать
                // запрос с bbox (координаты в журнале запрещены). Диагностика QL —
                // локальным qlprobe-прогоном.
                return nil, fmt.Errorf("%s: HTTP %d", hostOf(endpoint), resp.StatusCode)
        }
        var out overpassReply
        if err := json.Unmarshal(body, &out); err != nil {
                return nil, fmt.Errorf("%s: не-JSON: %v", hostOf(endpoint), err)
        }
        return &out, nil
}

// ── Overpass QL ──

type bboxRect struct{ south, west, north, east float64 }

func bbox(p model.GeoPoint, radiusM float64) bboxRect {
        dLat := radiusM / 111_320.0
        dLng := dLat / math.Cos(p.Lat*math.Pi/180)
        if dLng > 179 {
                dLng = 179
        }
        return bboxRect{
                south: p.Lat - dLat, north: p.Lat + dLat,
                west: p.Lng - dLng, east: p.Lng + dLng,
        }
}

func (b bboxRect) String() string {
        // Порядок Overpass: south,west,north,east; %.5f ≈ точность ~1 м.
        return fmt.Sprintf("%.5f,%.5f,%.5f,%.5f", b.south, b.west, b.north, b.east)
}

// buildQuery — единый запрос: пешая сеть + пешеходные зоны-полигоны +
// исключения (вода/ж-д/трассы/стройки/промзоны/военные). out geom — геометрия
// прямо в ответе.
func buildQuery(b bboxRect) string {
        var q strings.Builder
        q.WriteString(`[out:json][timeout:15];`)
        box := "(" + b.String() + ");"
        q.WriteString("(")
        // Пешая сеть (линии): тротуары, дорожки, pedestrian-улицы, ступени,
        // жилые/просёлочные проезды, велосипедные при foot != no.
        q.WriteString(`way["highway"~"^(footway|path|pedestrian|steps|living_street|track|cycleway|bridleway)$"]["foot"!~"^(no|private)$"]` + box)
        q.WriteString(`way["foot"="designated"]["highway"]` + box)
        // Исключения-линии: трассы, ж/д, водотоки.
        q.WriteString(`way["highway"~"^(motorway|motorway_link|trunk|trunk_link|construction)$"]` + box)
        q.WriteString(`way["railway"~"^(rail|tram|light_rail|subway|funicular|monorail|narrow_gauge)$"]` + box)
        q.WriteString(`way["waterway"~"^(river|canal|stream|drain|riverbank|ditch)$"]` + box)
        // Исключения-полигоны: вода, стройки/промзоны/военные/бассейны.
        q.WriteString(`way["natural"="water"]` + box)
        q.WriteString(`way["landuse"~"^(construction|industrial|quarry|landfill|military|basin|railway)$"]` + box)
        // Пешеходные зоны-полигоны: парки/сады/площадки/скверы/площади.
        q.WriteString(`way["leisure"~"^(park|garden|playground|pitch|track|dog_park|nature_reserve|golf_course)$"]` + box)
        q.WriteString(`way["landuse"~"^(village_green|cemetery|recreation_ground)$"]` + box)
        q.WriteString(`way["place"="square"]` + box)
        q.WriteString(`way["highway"="pedestrian"]["area"="yes"]` + box)
        // Крупные объекты бывают мультиполигонами (relations).
        q.WriteString(`relation["leisure"~"^(park|garden|playground)$"]` + box)
        q.WriteString(`relation["natural"="water"]` + box)
        q.WriteString(`relation["place"="square"]` + box)
        q.WriteString(`relation["landuse"~"^(construction|industrial|quarry|military)$"]` + box)
        // ВАЖНО: union закрывается «);» — без семиколона парсер Overpass даёт
        // HTTP 400 на «)out» (проверено live на зеркалах de/mail.ru/kumi).
        q.WriteString(");")
        q.WriteString("out geom;")
        return q.String()
}

func hostOf(endpoint string) string {
        if u, err := url.Parse(endpoint); err == nil {
                return u.Host
        }
        return endpoint
}

func cellKey(p model.GeoPoint) string {
        return strconv.FormatInt(int64(math.Round(p.Lat*10)), 10) + ":" +
                strconv.FormatInt(int64(math.Round(p.Lng*10)), 10)
}

// ── разбор ответа Overpass (out geom) ──

type overpassReply struct {
        Elements []overpassElement `json:"elements"`
}

type overpassElement struct {
        Type     string            `json:"type"`
        ID       int64             `json:"id"`
        Tags     map[string]string `json:"tags"`
        Geometry []overpassPoint   `json:"geometry"` // у way при out geom
        Members  []overpassMember  `json:"members"`  // у relation при out geom
}

type overpassMember struct {
        Type     string          `json:"type"`
        Ref      int64           `json:"ref"`
        Role     string          `json:"role"`
        Geometry []overpassPoint `json:"geometry"`
}

type overpassPoint struct {
        Lat float64 `json:"lat"`
        Lon float64 `json:"lon"`
}

type counts struct{ zones, footways, exclusions int }

// Классификация тегов (единый источник правды для way/rel).
var (
        footwaySet = map[string]bool{
                "footway": true, "path": true, "pedestrian": true, "steps": true,
                "living_street": true, "track": true, "cycleway": true, "bridleway": true,
        }
        exclRoadSet = map[string]bool{
                "motorway": true, "motorway_link": true, "trunk": true,
                "trunk_link": true, "construction": true,
        }
        exclRailSet = map[string]bool{
                "rail": true, "tram": true, "light_rail": true, "subway": true,
                "funicular": true, "monorail": true, "narrow_gauge": true,
        }
        exclWaterwaySet = map[string]bool{
                "river": true, "canal": true, "stream": true, "drain": true,
                "riverbank": true, "ditch": true,
        }
        exclLanduseSet = map[string]bool{
                "construction": true, "industrial": true, "quarry": true,
                "landfill": true, "military": true, "basin": true, "railway": true,
        }
        zoneLeisureSet = map[string]bool{
                "park": true, "garden": true, "playground": true, "pitch": true,
                "track": true, "dog_park": true, "nature_reserve": true, "golf_course": true,
        }
        zoneLanduseSet = map[string]bool{
                "village_green": true, "cemetery": true, "recreation_ground": true,
        }
        exclKindLanduse = map[string]string{
                "construction": "construction", "industrial": "industrial",
                "quarry": "industrial", "landfill": "industrial",
                "military": "military", "basin": "water", "railway": "railway",
        }
)

// classify — тип элемента по тегам: пешая линия / пешеходный полигон /
// исключение. Второй возврат: kind для исключений.
func classify(tags map[string]string) (kind, exclKind string) {
        if tags == nil {
                return "", ""
        }
        if hw := tags["highway"]; hw != "" {
                // pedestrian + area=yes — пешеходная площадь (полигон), не линия.
                if hw == "pedestrian" && tags["area"] == "yes" {
                        return "zone", ""
                }
                if footwaySet[hw] && tags["foot"] != "no" && tags["foot"] != "private" {
                        return "footway", ""
                }
                if exclRoadSet[hw] {
                        return "exclusion", "road"
                }
        }
        if rw := tags["railway"]; rw != "" && exclRailSet[rw] {
                return "exclusion", "railway"
        }
        if ww := tags["waterway"]; ww != "" && exclWaterwaySet[ww] {
                return "exclusion", "water"
        }
        if tags["natural"] == "water" {
                return "exclusion", "water"
        }
        if lu := tags["landuse"]; lu != "" && exclLanduseSet[lu] {
                return "exclusion", exclKindLanduse[lu]
        }
        if (tags["leisure"] != "" && zoneLeisureSet[tags["leisure"]]) ||
                (tags["landuse"] != "" && zoneLanduseSet[tags["landuse"]]) ||
                tags["place"] == "square" ||
                (tags["highway"] == "pedestrian" && tags["area"] == "yes") {
                return "zone", ""
        }
        return "", ""
}

// litOf — освещённость зоны (ТЗ 4.3): lit=yes/no, отсутствует → nil.
func litOf(tags map[string]string) *bool {
        switch tags["lit"] {
        case "yes":
                v := true
                return &v
        case "no":
                v := false
                return &v
        }
        return nil
}

func isClosed(pts []overpassPoint) bool {
        return len(pts) >= 4 && pts[0] == pts[len(pts)-1]
}

// wktLineString — WKT LineString по геометрии Overpass; nil, если точек < 2.
func wktLineString(pts []overpassPoint) string {
        if len(pts) < 2 {
                return ""
        }
        var b strings.Builder
        b.WriteString("LINESTRING(")
        for i, pt := range pts {
                if i > 0 {
                        b.WriteByte(',')
                }
                fmt.Fprintf(&b, "%.7f %.7f", pt.Lon, pt.Lat)
        }
        b.WriteByte(')')
        return b.String()
}

// wktPolygon — WKT Polygon по замкнутому контуру; nil, если контур не замкнут
// или короче 4 точек.
func wktPolygon(pts []overpassPoint) string {
        if !isClosed(pts) {
                return ""
        }
        var b strings.Builder
        b.WriteString("POLYGON((")
        for i, pt := range pts {
                if i > 0 {
                        b.WriteByte(',')
                }
                fmt.Fprintf(&b, "%.7f %.7f", pt.Lon, pt.Lat)
        }
        b.WriteString("))")
        return b.String()
}

// store — заливка разобранного ответа в PostGIS одной транзакцией
// (upsert: повторная выгрузка идемпотентна) + отметка покрытия.
func (f *Fetcher) store(ctx context.Context, r *overpassReply, center model.GeoPoint, radiusM float64) (counts, error) {
        var n counts
        tx, err := f.st.Pool().Begin(ctx)
        if err != nil {
                return n, err
        }
        defer tx.Rollback(ctx)

        upsertFoot := `INSERT INTO osm_footways (way_id, geom)
                VALUES ($1, ST_MakeValid(ST_GeomFromText($2,4326)))
                ON CONFLICT (way_id) DO UPDATE SET geom = EXCLUDED.geom`
        upsertZone := `INSERT INTO osm_pedestrian_zones (osm_zone_id, geom, lit)
                VALUES ($1, ST_MakeValid(ST_GeomFromText($2,4326)), $3)
                ON CONFLICT (osm_zone_id) DO UPDATE SET geom = EXCLUDED.geom, lit = EXCLUDED.lit`
        upsertExcl := `INSERT INTO osm_exclusions (osm_zone_id, geom, kind)
                VALUES ($1, ST_MakeValid(ST_GeomFromText($2,4326)), $3)
                ON CONFLICT (osm_zone_id) DO UPDATE SET geom = EXCLUDED.geom, kind = EXCLUDED.kind`

        addPoly := func(id string, pts []overpassPoint, lit *bool, kind, exclKind string) error {
                wkt := wktPolygon(pts)
                if wkt == "" {
                        return nil
                }
                switch kind {
                case "zone":
                        if _, err := tx.Exec(ctx, upsertZone, id, wkt, lit); err != nil {
                                return err
                        }
                        n.zones++
                        return nil
                case "exclusion":
                        if _, err := tx.Exec(ctx, upsertExcl, id, wkt, exclKind); err != nil {
                                return err
                        }
                        n.exclusions++
                        return nil
                }
                return nil
        }

        for _, el := range r.Elements {
                switch el.Type {
                case "way":
                        kind, exclKind := classify(el.Tags)
                        switch kind {
                        case "footway":
                                if wkt := wktLineString(el.Geometry); wkt != "" {
                                        if _, err := tx.Exec(ctx, upsertFoot, el.ID, wkt); err != nil {
                                                return n, err
                                        }
                                        n.footways++
                                }
                        case "zone":
                                if err := addPoly(fmt.Sprintf("way/%d", el.ID), el.Geometry,
                                        litOf(el.Tags), "zone", ""); err != nil {
                                        return n, err
                                }
                        case "exclusion":
                                // Замкнутый контур (вода) — полигон; линии (ж/д, трассы,
                                // водотоки) — LineString (ExcludedAt: ST_Intersects).
                                if isClosed(el.Geometry) {
                                        if err := addPoly(fmt.Sprintf("way/%d", el.ID), el.Geometry,
                                                nil, "exclusion", exclKind); err != nil {
                                                return n, err
                                        }
                                } else if wkt := wktLineString(el.Geometry); wkt != "" {
                                        if _, err := tx.Exec(ctx, upsertExcl,
                                                fmt.Sprintf("way/%d", el.ID), wkt, exclKind); err != nil {
                                                return n, err
                                        }
                                        n.exclusions++
                                }
                        }
                case "relation":
                        kind, exclKind := classify(el.Tags)
                        if kind != "zone" && kind != "exclusion" {
                                continue
                        }
                        // Мультиполигон: внешние контуры заливаем как отдельные полигоны.
                        // Внутренние «дыры» игнорируем — консервативно в пользу зон.
                        for _, m := range el.Members {
                                if m.Type != "way" {
                                        continue
                                }
                                if kind == "zone" && m.Role != "" && m.Role != "outer" {
                                        continue
                                }
                                id := fmt.Sprintf("rel/%d/m/%d", el.ID, m.Ref)
                                if !isClosed(m.Geometry) {
                                        if kind == "exclusion" {
                                                if wkt := wktLineString(m.Geometry); wkt != "" {
                                                        if _, err := tx.Exec(ctx, upsertExcl, id, wkt, exclKind); err != nil {
                                                                return n, err
                                                        }
                                                        n.exclusions++
                                                }
                                        }
                                        continue
                                }
                                if kind == "zone" {
                                        if err := addPoly(id, m.Geometry, litOf(el.Tags), "zone", ""); err != nil {
                                                return n, err
                                        }
                                } else if err := addPoly(id, m.Geometry, nil, "exclusion", exclKind); err != nil {
                                        return n, err
                                }
                        }
                }
        }

        // Отметка покрытия (TTL проверяется по fetched_at) + уборка старых отметок.
        if _, err := tx.Exec(ctx, `
                INSERT INTO osm_fetches (center, radius_m)
                VALUES (ST_SetSRID(ST_MakePoint($1,$2),4326), $3)`,
                center.Lng, center.Lat, int(radiusM)); err != nil {
                return n, err
        }
        if _, err := tx.Exec(ctx,
                `DELETE FROM osm_fetches WHERE fetched_at < now() - interval '60 days'`); err != nil {
                return n, err
        }

        if err := tx.Commit(ctx); err != nil {
                return n, err
        }
        return n, nil
}
