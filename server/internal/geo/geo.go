// Package geo — гео-математика MVP-1: расстояния, азимут, полигоны, ячейки района.
package geo

import (
        "crypto/sha256"
        "encoding/hex"
        "fmt"
        "math"
        "strings"

        "shards/internal/model"
)

const earthRadiusM = 6371008.8

// DistanceM — расстояние по гаверсинусу, метры.
func DistanceM(a, b model.GeoPoint) float64 {
        la1, la2 := rad(a.Lat), rad(b.Lat)
        dla := rad(b.Lat - a.Lat)
        dlo := rad(b.Lng - a.Lng)
        h := math.Sin(dla/2)*math.Sin(dla/2) + math.Cos(la1)*math.Cos(la2)*math.Sin(dlo/2)*math.Sin(dlo/2)
        return 2 * earthRadiusM * math.Asin(math.Min(1, math.Sqrt(h)))
}

// BearingDeg — азимут из точки a в b, градусы 0–359 (стрелка компаса радара).
func BearingDeg(a, b model.GeoPoint) float64 {
        la1, la2 := rad(a.Lat), rad(b.Lat)
        dlo := rad(b.Lng - a.Lng)
        y := math.Sin(dlo) * math.Cos(la2)
        x := math.Cos(la1)*math.Sin(la2) - math.Sin(la1)*math.Cos(la2)*math.Cos(dlo)
        deg := math.Atan2(y, x) * 180 / math.Pi
        return math.Mod(deg+360, 360)
}

// Shift — точка, смещённая на distM метров по азимуту bearingDeg (кольцо кандидатов).
func Shift(p model.GeoPoint, distM, bearingDeg float64) model.GeoPoint {
        br := rad(bearingDeg)
        la1 := rad(p.Lat)
        lo1 := rad(p.Lng)
        dr := distM / earthRadiusM
        la2 := math.Asin(math.Sin(la1)*math.Cos(dr) + math.Cos(la1)*math.Sin(dr)*math.Cos(br))
        lo2 := lo1 + math.Atan2(math.Sin(br)*math.Sin(dr)*math.Cos(la1), math.Cos(dr)-math.Sin(la1)*math.Sin(la2))
        return model.GeoPoint{Lat: deg(la2), Lng: math.Mod(deg(lo2)+540, 360) - 180}
}

// PointInPolygon — луч к востоку (even-odd). Кольцо с «дырой» задаётся двумя
// полигонами: внешний плюс обратный обход внутреннего.
func PointInPolygon(p model.GeoPoint, poly []model.GeoPoint) bool {
        inside := false
        j := len(poly) - 1
        for i := 0; i < len(poly); i++ {
                pi, pj := poly[i], poly[j]
                if (pi.Lng > p.Lng) != (pj.Lng > p.Lng) &&
                        p.Lat < (pj.Lat-pi.Lat)*(p.Lng-pi.Lng)/(pj.Lng-pi.Lng)+pi.Lat {
                        inside = !inside
                }
                j = i
        }
        return inside
}

// DistrictCell — ячейка района для лимита «≤20 спавнов/час на район» (ТЗ 3.1).
// Сетка 0.05° ≈ 5.5×5.5 км, детерминированная, без внешних зависимостей.
func DistrictCell(p model.GeoPoint) string {
        return fmt.Sprintf("d%.0f.%.0f", math.Floor(p.Lat/0.05), math.Floor(p.Lng/0.05))
}

// Hash32 — SHA256 → hex от конкатенации частей (для seed-хешей commit-reveal).
func Hash32(parts ...string) string {
        h := sha256.Sum256([]byte(strings.Join(parts, "")))
        return hex.EncodeToString(h[:])
}

func rad(d float64) float64 { return d * math.Pi / 180 }
func deg(r float64) float64 { return r * 180 / math.Pi }
