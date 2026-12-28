package tracecheck

import (
	"math"
	"math/rand"
	"testing"

	"shards/internal/model"
)

// walkTrace — правдоподобная пешеходная трасса: старт на startM от осколка,
// движение к осколку со скоростью vMS м/с, точки каждые stepMS.
func walkTrace(n int, startM, vMS float64, stepMS int64) []model.SensorSample {
	return walkDirection(n, startM, vMS, stepMS, +1) // +1 — к осколку
}

// walkDirection — то же, но dir=-1 — движение ОТ осколка (для no_approach).
func walkDirection(n int, startM, vMS float64, stepMS int64, dir float64) []model.SensorSample {
	spawn := model.GeoPoint{Lat: 55.0002, Lng: 55.0002}
	first := model.GeoPoint{Lat: spawn.Lat - startM/111320.0, Lng: spawn.Lng}
	trace := make([]model.SensorSample, 0, n)
	var phase float64
	for i := 0; i < n; i++ {
		t := int64(i) * stepMS
		d := dir * vMS * float64(t) / 1000.0
		lat := first.Lat + d/111320.0 // dir=+1 → к осколку (на север)
		acc := 9.8 + 1.2*math.Sin(phase) + rand.Float64()*0.4 - 0.2
		phase += 1.1
		trace = append(trace, model.SensorSample{
			TMS:        t,
			Lat:        lat,
			Lng:        first.Lng,
			AccuracyM:  8,
			AccM:       acc,
			GyroM:      0.05 + rand.Float64()*0.08,
			MagM:       47 + rand.Float64()*3,
			HeadingDeg: 5 + rand.Float64()*10,
		})
	}
	return trace
}

func spawnPoint() model.GeoPoint { return model.GeoPoint{Lat: 55.0002, Lng: 55.0002} }

// validWalk — трасса с гарантированно валидной геометрией:
// 20 точек × 250 мс (4.75 с), v=1.5 → путь 7.1 м, финал ~24.9 м от осколка.
func validWalk() []model.SensorSample { return walkTrace(20, 32, 1.5, 250) }

func TestValidWalk(t *testing.T) {
	// ТЗ п.11.5: 12–20 точек, скорость 1.2–2.0 м/с, путь ≥5 м, финал ≤30 м,
	// живые датчики → валидно. Старт подбираем так, чтобы финал ≤30 м.
	cases := []struct {
		v, start float64
		n        int
	}{
		{1.2, 30.7, 20},
		{1.5, 32.1, 20},
		{2.0, 34.5, 20},
		{1.8, 30, 14}, // 14 точек (3.25 с): путь 5.85 м, финал 24.15 м
	}
	for _, c := range cases {
		tr := walkTrace(c.n, c.start, c.v, 250)
		if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); err != nil {
			t.Fatalf("скорость %.1f/%d точек: %v", c.v, c.n, err)
		}
	}
}

func TestTooShort(t *testing.T) {
	tr := walkTrace(5, 32, 1.5, 250)
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_too_short" {
		t.Fatalf("5 точек → trace_too_short, получили %v", err)
	}
}

func TestTooLong(t *testing.T) {
	tr := walkTrace(30, 32, 1.5, 250)
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_too_long" {
		t.Fatalf("30 точек → trace_too_long, получили %v", err)
	}
}

func TestTiming(t *testing.T) {
	// Шаг 100 мс < 150.
	tr := walkTrace(20, 32, 1.5, 100)
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_timing" {
		t.Fatalf("шаг 100 мс → trace_timing, получили %v", err)
	}
	// Шаг 1200 мс > 1000.
	tr = walkTrace(14, 32, 1.5, 1200)
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_timing" {
		t.Fatalf("шаг 1200 мс → trace_timing, получили %v", err)
	}
	// Окно 2 с < 2.5 с при валидных шагах (шаг 200 мс).
	tr = walkTrace(12, 32, 1.5, 200)
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_timing" {
		t.Fatalf("окно 2.2 с → trace_timing, получили %v", err)
	}
	// t_ms назад.
	tr = validWalk()
	tr[5].TMS = tr[4].TMS - 10
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_timing" {
		t.Fatalf("обратное время → trace_timing, получили %v", err)
	}
}

func TestNoMovement(t *testing.T) {
	// ТЗ п.11.3: одинаковые координаты — impossible_speed/no_movement.
	tr := validWalk()
	for i := range tr {
		tr[i].Lat = tr[0].Lat
		tr[i].Lng = tr[0].Lng
	}
	err := Validate(Input{Trace: tr, Spawn: spawnPoint()})
	if Code(err) != "impossible_speed" && Code(err) != "no_movement" {
		t.Fatalf("стояние → impossible_speed/no_movement, получили %v", err)
	}
}

func TestTeleportInTrace(t *testing.T) {
	// ТЗ п.11.4: прыжок 100 м за 1 шаг → impossible_speed.
	tr := validWalk()
	tr[7].Lat += 100.0 / 111320.0
	err := Validate(Input{Trace: tr, Spawn: spawnPoint()})
	if Code(err) != "impossible_speed" && Code(err) != "trace_displacement" {
		t.Fatalf("прыжок 100 м → impossible_speed, получили %v", err)
	}
}

func TestTooFar(t *testing.T) {
	tr := walkTrace(20, 120, 1.5, 250) // финал ~113 м от осколка
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "too_far" {
		t.Fatalf("финал далеко → too_far, получили %v", err)
	}
}

func TestNoApproach(t *testing.T) {
	// Старт 40 м, движение ОТ осколка — приближения нет (no_approach
	// точнее too_far, проверяется первым).
	tr := walkDirection(20, 40, 1.2, 250, -1)
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "no_approach" {
		t.Fatalf("отдаление → no_approach, получили %v", err)
	}
	// Стояние в 40 м: путь есть, приближения нет (движение вбок по параллели).
	tr2 := validWalk()
	for i := range tr2 {
		d := 1.5 * float64(tr2[i].TMS) / 1000.0
		tr2[i].Lat = spawnPoint().Lat - 40.0/111320.0
		tr2[i].Lng = spawnPoint().Lng + d/63862.0 // 1° долготы на широте 55°
	}
	if err := Validate(Input{Trace: tr2, Spawn: spawnPoint()}); Code(err) != "no_approach" {
		t.Fatalf("движение вбок в 40 м → no_approach, получили %v", err)
	}
}

func TestSensorsStatic(t *testing.T) {
	// Константные датчики (телефон лежит) при валидной геометрии.
	tr := validWalk()
	for i := range tr {
		tr[i].AccM = 9.8
		tr[i].GyroM = 0.0
		tr[i].MagM = 48
	}
	err := Validate(Input{Trace: tr, Spawn: spawnPoint()})
	if Code(err) != "sensors_static" {
		t.Fatalf("константные датчики → sensors_static, получили %v", err)
	}
	// Пила в коридоре, но нулевой разброс acc при движении.
	tr = validWalk()
	for i := range tr {
		tr[i].AccM = 9.8
		tr[i].GyroM = 0.4 + float64(i%2)*0.01
		tr[i].MagM = 48 + float64(i%3)*0.02
	}
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "sensors_static" {
		t.Fatalf("acc без разброса → sensors_static, получили %v", err)
	}
}

func TestAccOutOfRange(t *testing.T) {
	// Все точки с acc 20 м/с² — sensors_static (вне коридора >10%).
	tr := validWalk()
	for i := range tr {
		tr[i].AccM = 20
	}
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "sensors_static" {
		t.Fatalf("acc вне коридора → sensors_static, получили %v", err)
	}
}

func TestHeadingJump(t *testing.T) {
	tr := validWalk()
	tr[6].HeadingDeg = 359
	tr[7].HeadingDeg = 0   // wrap-around — допустимо
	tr[9].HeadingDeg = 200 // резкий разворот без wrap — отказ
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_heading" {
		t.Fatalf("резкий поворот → trace_heading, получили %v", err)
	}
}

func TestHeadingWrapOK(t *testing.T) {
	tr := validWalk()
	for i := range tr {
		tr[i].HeadingDeg = float64((359 + i) % 360) // плавный переход через 0
	}
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); err != nil {
		t.Fatalf("wrap-around не должен отказывать: %v", err)
	}
}

func TestTeleportVsConfirmed(t *testing.T) {
	tr := validWalk()
	prev := model.GeoPoint{Lat: tr[0].Lat + 300.0/111320.0, Lng: tr[0].Lng}
	err := Validate(Input{Trace: tr, Spawn: spawnPoint(), LastConfirmed: &prev, LastConfirmedAge: 2})
	if Code(err) != "teleport" {
		t.Fatalf("300 м за 2 с от подтверждённой позиции → teleport, получили %v", err)
	}
	// То же расстояние, но за 30 с — допустимо (10 м/с < 25).
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint(), LastConfirmed: &prev, LastConfirmedAge: 30}); err != nil {
		t.Fatalf("реалистичная скорость: %v", err)
	}
}

func TestAccuracy(t *testing.T) {
	tr := validWalk()
	tr[3].AccuracyM = 50
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "gps_inaccurate" {
		t.Fatalf("accuracy 50 → gps_inaccurate, получили %v", err)
	}
	// 2 точки ≤40 допустимы, 3 — нет.
	tr = validWalk()
	tr[3].AccuracyM, tr[6].AccuracyM = 38, 39
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); err != nil {
		t.Fatalf("2 исключения допустимы: %v", err)
	}
	tr[10].AccuracyM = 39
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "gps_inaccurate" {
		t.Fatalf("3 исключения → gps_inaccurate, получили %v", err)
	}
	// Финальная обязана быть ≤30.
	tr = validWalk()
	tr[3].AccuracyM = 38
	tr[len(tr)-1].AccuracyM = 38
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "gps_inaccurate" {
		t.Fatalf("финальная с accuracy 38 → gps_inaccurate, получили %v", err)
	}
}

func TestNaNRejected(t *testing.T) {
	tr := validWalk()
	tr[4].Lng = math.NaN()
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_invalid" {
		t.Fatalf("NaN → trace_invalid, получили %v", err)
	}
}
