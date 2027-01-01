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

// realGpsTrace — трасса ровно той формы, какую пишет клиент
// (sensor_trace.dart) на живом телефоне: точки-сэмплы каждые 250 мс
// (таймер), координаты в сэмпле — ПОСЛЕДНИЙ GPS-фикс (1 Гц, с паузами
// 1–2 с между фиксами), accuracy — точность фикса (6–20 м), датчики —
// сглаженные модули с живым разбросом. Фиксы приходят в моменты fixTimesMS,
// между ними сэмплы несут прежнюю позицию — «ступеньки», а не плавный ход.
func realGpsTrace(n int, startM, vMS float64, fixTimesMS []int64, fixAcc []float64) []model.SensorSample {
	spawn := spawnPoint()
	lat := func(m float64) float64 { return spawn.Lat - m/111320.0 } // старт южнее, движение к осколку (на север)
	trace := make([]model.SensorSample, 0, n)
	var phase float64
	fixIdx := 0
	for i := 0; i < n; i++ {
		t := int64(i) * 250
		for fixIdx+1 < len(fixTimesMS) && t >= fixTimesMS[fixIdx+1] {
			fixIdx++
		}
		moved := vMS * float64(fixTimesMS[fixIdx]) / 1000.0
		acc := fixAcc[fixIdx%len(fixAcc)]
		phase += 1.1
		trace = append(trace, model.SensorSample{
			TMS:        t,
			Lat:        lat(startM - moved),
			Lng:        spawn.Lng,
			AccuracyM:  acc,
			AccM:       9.8 + 1.2*math.Sin(phase) + rand.Float64()*0.4 - 0.2,
			GyroM:      0.05 + rand.Float64()*0.08,
			MagM:       47 + rand.Float64()*3,
			HeadingDeg: 5 + rand.Float64()*10,
		})
	}
	return trace
}

// TestRealisticOneHzGpsWalk — полевой случай 31.12 (12:24 MSK): реальная
// трасса с GPS 1 Гц и паузами 1–2 с между фиксами, accuracy 6–20 м обязана
// проходить. Клиент пишет сэмплы 250 мс, но позицию меняет только при
// свежем фиксе: при паузах ступеньки редкие и «путь» короткий (31.12: путь
// 3.9 м при MinPathM=5 → 422 no_movement на живой ходьбе — POST
// /attestations 422 без [anticheat]-строки).
func TestRealisticOneHzGpsWalk(t *testing.T) {
	cases := []struct {
		name     string
		n        int
		startM   float64
		vMS      float64
		fixTimes []int64
		acc      []float64
	}{
		// 16 точек (4 с), фиксы 1 Гц с паузами 1.2 и 1.7 с.
		{"16 точек, паузы 1.2/1.7 с", 16, 28, 1.4, []int64{0, 1200, 2900, 3500},
			[]float64{8, 14, 20, 6}},
		// 12 точек (2.75 с), фиксы через 2 с — минимум ТЗ.
		{"12 точек, пауза 2 с", 12, 27, 1.3, []int64{0, 2000},
			[]float64{12, 18}},
		// 16 точек, фиксы с точностью 18–20 м (плохой, но живой GPS).
		{"16 точек, accuracy 18–20", 16, 28, 1.5, []int64{0, 1100, 1800, 3600},
			[]float64{18, 19, 20, 20}},
	}
	for _, c := range cases {
		tr := realGpsTrace(c.n, c.startM, c.vMS, c.fixTimes, c.acc)
		if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); err != nil {
			t.Fatalf("%s: реальная трасса отклонена: %v", c.name, err)
		}
	}
}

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
	// ТЗ п.11.3: одинаковые координаты — no_movement (impossible_speed
	// больше не ставится за повтор фикса — шум-толерантная геометрия).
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
	// ТЗ п.11.4: прыжок 100 м за 1 шаг → impossible_speed (жёсткий потолок
	// скачка 60 м — телепорт-масштаб).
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
	// Полевой баг 29.12 (16:58 MSK): честная ходьба ловила 422 trace_heading
	// «поворот 178° за шаг 9 > 150°» — на шаге 250 мс смещение пешехода
	// ~0.3–0.7 м меньше шума GPS, GPS-heading между соседними точками
	// почти случайный, а легитимный разворот на 180° превышал бы любой
	// порог <180°. Повороты/шум больше НЕ гейтятся — только диапазон.
	tr[6].HeadingDeg = 359
	tr[7].HeadingDeg = 0   // wrap-around — допустимо
	tr[9].HeadingDeg = 200 // «разворот» 160° за шаг — честная ходьба, проходит
	tr[10].HeadingDeg = 22 // скачок 178° — ровно полевой случай, проходит
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); err != nil {
		t.Fatalf("шумный GPS-heading честной ходьбы не должен гейтиться: %v", err)
	}

	// Вне диапазона [0,360) — по-прежнему отказ (мусор/сломанный клиент).
	tr[11].HeadingDeg = 400
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "trace_heading" {
		t.Fatalf("heading 400° → trace_heading, получили %v", err)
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

// noisyRealWalk — «полевая» трасса (эмуляция реального телефона): GPS 1 Гц,
// шум фиксов ±9–11 м, клиент сэмплирует 4 точки на фикс (250 мс). Требование
// полевого теста eb68f59: такая трасса ОБЯЗАНА проходить Validate — раньше
// сырые шаги давали 422 impossible_speed и бан после 3 подач.
func noisyRealWalk() []model.SensorSample {
	spawn := spawnPoint()
	// шум фиксов, м (детерминированный; 5 фиксов на окно 4.75 с)
	offsets := []float64{9, -7, 11, -9, -8}
	var tr []model.SensorSample
	t := int64(0)
	for fi := 0; len(tr) < 20; fi++ {
		progress := 2.0 * float64(t) / 1000.0 // пешеход 2 м/с
		lat := spawn.Lat - (40.0-progress+offsets[fi])/111320.0
		for k := 0; k < 4 && len(tr) < 20; k++ {
			tr = append(tr, model.SensorSample{
				TMS:        t + int64(k)*250,
				Lat:        lat,
				Lng:        spawn.Lng,
				AccuracyM:  10,
				AccM:       9.8 + 0.6*float64(k%3),
				GyroM:      0.05 + 0.04*float64(k%3),
				MagM:       47 + 1.5*float64(k%3),
				HeadingDeg: 350,
			})
		}
		t += 1000
	}
	return tr
}

func TestNoisyRealWalk(t *testing.T) {
	// Реальная ходьба 1 Гц с шумом ±10 м обязана проходить (полевой баг
	// eb68f59: impossible_speed на живой ходьбе → 3 флага → shadowban).
	tr := noisyRealWalk()
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); err != nil {
		t.Fatalf("шумная ходьба 1 Гц ±10 м отклонена: %v", err)
	}
}

func TestGpsNoiseOutliersRejected(t *testing.T) {
	// Трасса-мусор: скачки ~35 м в большинстве шагов (правдоподобный
	// максимум при acc 8+8 ≈ 24.5 м) → слишком много выбросов → отказ.
	tr := walkTrace(20, 32, 1.5, 250)
	for i := 1; i < len(tr); i += 2 {
		tr[i].Lat += 35.0 / 111320.0
	}
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "impossible_speed" {
		t.Fatalf("трасса из GPS-скачков → impossible_speed, получили %v", err)
	}
}

func TestWindowSpeedRejected(t *testing.T) {
	// Плавная «езда» 8 м/с без единого скачка: каждый шаг правдоподобен,
	// но средняя скорость окна — не пешеход.
	tr := walkTrace(20, 40, 8.0, 250)
	if err := Validate(Input{Trace: tr, Spawn: spawnPoint()}); Code(err) != "impossible_speed" {
		t.Fatalf("плавные 8 м/с → impossible_speed, получили %v", err)
	}
}
