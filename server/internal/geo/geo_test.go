package geo

import (
	"math"
	"testing"

	"shards/internal/model"
)

func TestDistanceKnownValues(t *testing.T) {
	// 1 градус долготы на экваторе ≈ 111.32 км.
	d := DistanceM(model.GeoPoint{Lat: 0, Lng: 0}, model.GeoPoint{Lat: 0, Lng: 1})
	if math.Abs(d-111319) > 500 {
		t.Fatalf("1° долготы на экваторе: %v (ожидалось ~111319 м)", d)
	}
	// 1 градус широты ≈ 111.2 км на любой широте.
	d2 := DistanceM(model.GeoPoint{Lat: 55, Lng: 30}, model.GeoPoint{Lat: 56, Lng: 30})
	if math.Abs(d2-111200) > 500 {
		t.Fatalf("1° широты: %v", d2)
	}
	// Нулевая точка.
	if DistanceM(model.GeoPoint{Lat: 10, Lng: 10}, model.GeoPoint{Lat: 10, Lng: 10}) > 0.001 {
		t.Fatal("расстояние точки до себя > 0")
	}
}

func TestBearing(t *testing.T) {
	// Строго на север — азимут 0.
	b := BearingDeg(model.GeoPoint{Lat: 55, Lng: 30}, model.GeoPoint{Lat: 56, Lng: 30})
	if math.Abs(b) > 0.1 {
		t.Fatalf("север: %v", b)
	}
	// Строго на восток — 90.
	b2 := BearingDeg(model.GeoPoint{Lat: 0, Lng: 30}, model.GeoPoint{Lat: 0, Lng: 31})
	if math.Abs(b2-90) > 0.1 {
		t.Fatalf("восток: %v", b2)
	}
}

func TestPointInPolygon(t *testing.T) {
	square := []model.GeoPoint{
		{Lat: 1, Lng: 1}, {Lat: 1, Lng: 2}, {Lat: 2, Lng: 2}, {Lat: 2, Lng: 1},
	}
	if !PointInPolygon(model.GeoPoint{Lat: 1.5, Lng: 1.5}, square) {
		t.Fatal("центр квадрата не попал в полигон")
	}
	if PointInPolygon(model.GeoPoint{Lat: 3, Lng: 3}, square) {
		t.Fatal("внешняя точка попала в полигон")
	}
}

func TestShiftRoundTrip(t *testing.T) {
	p := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	q := Shift(p, 300, 45)
	d := DistanceM(p, q)
	if math.Abs(d-300) > 2 {
		t.Fatalf("Shift 300 м: %v м", d)
	}
}

func TestDistrictCellStable(t *testing.T) {
	a := DistrictCell(model.GeoPoint{Lat: 55.75, Lng: 37.61})
	b := DistrictCell(model.GeoPoint{Lat: 55.751, Lng: 37.612})
	if a != b {
		t.Fatalf("соседние точки (внутри одной ячейки 0.05°) дали разные районы: %s vs %s", a, b)
	}
}

func TestHash32Deterministic(t *testing.T) {
	a := Hash32("x", "y")
	b := Hash32("x", "y")
	if a != b {
		t.Fatal("Hash32 недетерминирован")
	}
	// Конкатенация без разделителей — семантика ТЗ 3.1 (seed_server + seed_player):
	// Hash32("x","y") == Hash32("xy") — ожидаемое совпадение, не ошибка.
	if a != Hash32("xy") {
		t.Fatal("Hash32 не соответствует конкатенации ТЗ")
	}
	if len(a) != 64 {
		t.Fatalf("SHA256 hex должен быть 64 символа: %d", len(a))
	}
}
