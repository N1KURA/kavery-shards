// Package tracecheck — серверная проверка «реально дошёл» (ТЗ «закрыть
// читерство» п.5): 12–20 точек с шагом 250 мс, GPS-геометрия (скорости,
// путь ≥5 м, приближение к осколку, отсутствие телепортов), физика
// датчиков (акселерометр/гироскоп/магнитометр живого пешехода).
//
// Ни одно поле клиента не является доказательством: только формализованные
// правила над присланной трассой (сервер не доверяет точкам, но отклоняет
// всё, что не похоже на реальное перемещение).
package tracecheck

import (
	"fmt"
	"math"

	"shards/internal/geo"
	"shards/internal/model"
)

// Параметры ТЗ п.5 (422-коды — в Code).
const (
	MinPoints           = 10  // минимум точек (ТЗ: 12–20, сервер ≥10)
	MaxPoints           = 25  // верхняя граница массива
	MinStepMS           = 150 // dt между соседними точками, мс
	MaxStepMS           = 1000
	MinDurationMS       = 2500 // общая длительность окна
	MaxDurationMS       = 6000
	MaxAccuracyM        = 30.0 // каждая точка (до 2 точек-исключений ≤40)
	MaxAccuracyOutlierM = 40.0
	MaxAccuracyOutliers = 2
	// Скорость по СЫРЫМ 250-мс шагам НЕ проверяется (полевой баг eb68f59:
	// 1 Гц GPS + шум ±10–20 м давал 40–80 м/с фиктивной скорости на каждом
	// скачке фикса — 422 impossible_speed на живой ходьбе, 3 флага →
	// shadowban). Вместо неё: правдоподобный максимум смещения за шаг с
	// допуском на ошибку GPS, счётчик выбросов и средняя скорость окна.
	MaxStepSpeedMS   = 2.8  // правдоподобная скорость пешехода (в допуске шага)
	MaxStepJumpM     = 60.0 // жёсткий потолок скачка за шаг — телепорт-масштаб
	GpsNoiseBudget   = 1.5  // допуск шага: ×сумма accuracy двух точек
	MaxGpsNoiseSteps = 4    // шагов-выбросов сверх правдоподобия (больше — шум, отказ)
	MaxWindowSpeedMS = 3.0  // средняя скорость окна (первая→последняя), база
	// Порог «пути» откалиброван под живой GPS 1 Гц: клиент несёт позицию
	// сэмпла между фиксами (ступеньки), при паузах 1–2 с за окно 2.75–4 с
	// честная ходьба набирает 2.6–4.9 м (полевой лог 31.12, 12:24 MSK:
	// путь 4.9 м при пороге 5 → 422 no_movement на живом пешеходе). Порог
	// 2 м отсекает только трассу из одного фикса без смещения; стояние с
	// GPS-шумом ловят датчики (std acc/gyro/mag — sensors_static), а не
	// геометрия.
	MinPathM           = 2.0  // суммарный путь ≥2 м (живое перемещение между фиксами)
	MaxFinalFromSpawnM = 30.0 // финальная точка ≤30 м от осколка
	// Приближение — тот же расчёт: 1.3–1.5 м/с × окно 2.75–4 с с паузами
	// между фиксами даёт 2.6–4.9 м. Порог 2 м: стартовавший дальше 35 м
	// обязан сместиться к осколку хотя бы на живой шаг между фиксами;
	// финальный гейт ≤30 м (too_far) остаётся главным.
	MinApproachM        = 2.0 // приближение ≥2 м, если стартовали дальше 35 м
	ApproachStartM      = 35.0
	MaxDisplacementM    = 40.0 // |первая—последняя| ≤40 м
	MaxConfirmedSpeedMS = 25.0 // к последней подтверждённой позиции
	AccMinMS2           = 5.0  // коридор модуля ускорения
	AccMaxMS2           = 14.0
	AccOutlierShare     = 0.10 // ≤10% точек вне коридора
	AccStdMin           = 0.25 // разброс акселерометра живого движения
	MinMovingPathM      = 3.0  // порог «движение» для проверки acc_std
	GyroMagStdMin       = 0.01 // не константный поток датчика
)

// Error — отказ с кодом (код попадает в HTTP-ответ и reject_reason).
type Error struct {
	Code string
	Msg  string
}

func (e *Error) Error() string { return e.Msg }

// Code — код отказа ("" если не Error).
func Code(err error) string {
	if e, ok := err.(*Error); ok {
		return e.Code
	}
	return ""
}

func reject(code, format string, args ...any) error {
	return &Error{Code: code, Msg: code + ": " + fmt.Sprintf(format, args...)}
}

// Input — контекст проверки.
type Input struct {
	Trace            []model.SensorSample
	Spawn            model.GeoPoint  // точка осколка
	LastConfirmed    *model.GeoPoint // последняя подтверждённая позиция (скан/аттестация)
	LastConfirmedAge float64         // секунд с последнего подтверждения
}

// Validate — полный конвейер п.5.5–5.7. Порядок фиксирован: сначала
// структура/тайминг, затем GPS-геометрия, затем датчики. Возврат nil —
// трасса правдоподобна.
func Validate(in Input) error {
	tr := in.Trace
	// ── 5.5 структура и тайминг ──
	if len(tr) < MinPoints {
		return reject("trace_too_short", "точек %d < %d", len(tr), MinPoints)
	}
	if len(tr) > MaxPoints {
		return reject("trace_too_long", "точек %d > %d", len(tr), MaxPoints)
	}
	for i, p := range tr {
		if !finite(p.Lat) || !finite(p.Lng) || !finite(p.AccuracyM) ||
			!finite(p.AccM) || !finite(p.GyroM) || !finite(p.MagM) || !finite(p.HeadingDeg) {
			return reject("trace_invalid", "точка %d: нечисловое значение", i)
		}
	}
	prev := tr[0]
	for i := 1; i < len(tr); i++ {
		dt := tr[i].TMS - prev.TMS
		if dt <= 0 {
			return reject("trace_timing", "t_ms не строго возрастает в точке %d", i)
		}
		if dt < MinStepMS || dt > MaxStepMS {
			return reject("trace_timing", "шаг %d мс вне [%d,%d] в точке %d", dt, MinStepMS, MaxStepMS, i)
		}
		prev = tr[i]
	}
	duration := tr[len(tr)-1].TMS - tr[0].TMS
	if duration < MinDurationMS || duration > MaxDurationMS {
		return reject("trace_timing", "длительность %d мс вне [%d,%d]", duration, MinDurationMS, MaxDurationMS)
	}
	// accuracy_m ≤30 у каждой точки; до 2 точек с ≤40; финальная ≤30.
	outliers := 0
	for i, p := range tr {
		if p.AccuracyM <= MaxAccuracyM {
			continue
		}
		if p.AccuracyM <= MaxAccuracyOutlierM && i != len(tr)-1 {
			outliers++
			if outliers > MaxAccuracyOutliers {
				return reject("gps_inaccurate", "точка %d: accuracy %.1f м > %.0f (больше %d исключений)", i, p.AccuracyM, MaxAccuracyOutlierM, MaxAccuracyOutliers)
			}
			continue
		}
		return reject("gps_inaccurate", "точка %d: accuracy %.1f м > %.0f", i, p.AccuracyM, MaxAccuracyM)
	}
	if last := tr[len(tr)-1]; last.AccuracyM > MaxAccuracyM {
		return reject("gps_inaccurate", "финальная точка: accuracy %.1f м > %.0f", last.AccuracyM, MaxAccuracyM)
	}

	// ── 5.6 GPS-геометрия (шум-толерантная) ──
	// Скорость по сырым шагам не считается (см. комментарий к константам).
	// Вместо неё:
	//   • скачок >MaxStepJumpM за один шаг — телепорт, отказ сразу;
	//   • шаг-выброс: смещение выше правдоподобного максимума
	//     MaxStepSpeedMS×dt + GpsNoiseBudget×(acc_a+acc_b); таких шагов
	//     больше MaxGpsNoiseSteps — трасса целиком шум, отказ;
	//   • путь для no_movement копится с потолком правдоподобия на шаг —
	//     шум GPS не накручивает «движение» (стояние с шумом всё ещё может
	//     набрать путь, его ловят датчики — std acc/gyro — и nullifier).
	path := 0.0
	noiseSteps := 0
	for i := 1; i < len(tr); i++ {
		a := model.GeoPoint{Lat: tr[i-1].Lat, Lng: tr[i-1].Lng}
		b := model.GeoPoint{Lat: tr[i].Lat, Lng: tr[i].Lng}
		d := geo.DistanceM(a, b)
		dt := float64(tr[i].TMS-tr[i-1].TMS) / 1000.0
		if dt <= 0 {
			return reject("trace_timing", "нулевой dt в точке %d", i)
		}
		plausible := MaxStepSpeedMS*dt + GpsNoiseBudget*(tr[i-1].AccuracyM+tr[i].AccuracyM)
		if d > MaxStepJumpM {
			return reject("impossible_speed", "скачок %.1f м за один шаг (%d) — телепорт", d, i)
		}
		if d > plausible {
			noiseSteps++
			if noiseSteps > MaxGpsNoiseSteps {
				return reject("impossible_speed",
					"GPS-скачков %d из %d шагов — трасса не похожа на живой трек",
					noiseSteps, len(tr)-1)
			}
			path += plausible
		} else {
			path += d
		}
	}
	if path < MinPathM {
		return reject("no_movement", "суммарный путь %.2f м < %.0f", path, MinPathM)
	}
	first := model.GeoPoint{Lat: tr[0].Lat, Lng: tr[0].Lng}
	last := model.GeoPoint{Lat: tr[len(tr)-1].Lat, Lng: tr[len(tr)-1].Lng}
	dfl := geo.DistanceM(first, last)
	if dfl > MaxDisplacementM {
		return reject("trace_displacement", "расстояние первая—последняя %.1f м > %.0f", dfl, MaxDisplacementM)
	}
	// Средняя скорость окна с допуском на точность крайних точек: отсекает
	// только скорость заметно выше шумового бюджета (плавную езду); шум
	// ±10–20 м за окно 3–5 с иначе топит любую пороговую проверку.
	durS := float64(duration) / 1000.0
	if v := dfl / durS; v > MaxWindowSpeedMS+(tr[0].AccuracyM+tr[len(tr)-1].AccuracyM)/durS {
		return reject("impossible_speed", "средняя скорость %.1f м/с за %.1f с — не пешеход", v, durS)
	}
	dFirst := geo.DistanceM(first, in.Spawn)
	dLast := geo.DistanceM(last, in.Spawn)
	// Приближение ПЕРЕД too_far: пользователь, стоящий далеко от осколка,
	// получает точную причину (no_approach), а не общую too_far.
	if dFirst > ApproachStartM && dFirst-dLast < MinApproachM {
		return reject("no_approach", "приближение %.2f м < %.0f (старт %.1f м)", dFirst-dLast, MinApproachM, dFirst)
	}
	if dLast > MaxFinalFromSpawnM {
		return reject("too_far", "финальная точка %.1f м от осколка > %.0f", dLast, MaxFinalFromSpawnM)
	}
	// Относительно последней подтверждённой позиции — скорость ≤25 м/с.
	if in.LastConfirmed != nil {
		dt := in.LastConfirmedAge
		if dt <= 0 {
			dt = 1 // защита от деления на ноль: 1 с
		}
		if v := geo.DistanceM(*in.LastConfirmed, first) / dt; v > MaxConfirmedSpeedMS {
			return reject("teleport", "скорость %.1f м/с к последней позиции > %.0f", v, MaxConfirmedSpeedMS)
		}
	}

	// ── 5.7 датчики ──
	if err := checkAccelerometer(tr, path); err != nil {
		return err
	}
	if err := checkGyroMag(tr); err != nil {
		return err
	}
	return checkHeading(tr)
}

// checkAccelerometer — acc в [5.0,14.0] у ≥90% точек; std ≥0.25 при движении
// ≥3 м (иначе телефон лежит/трясётся в кармане у компьютера).
func checkAccelerometer(tr []model.SensorSample, pathM float64) error {
	inRange := 0
	vals := make([]float64, len(tr))
	for i, p := range tr {
		vals[i] = p.AccM
		if p.AccM >= AccMinMS2 && p.AccM <= AccMaxMS2 {
			inRange++
		}
	}
	share := float64(inRange) / float64(len(tr))
	if share < 1-AccOutlierShare {
		return reject("sensors_static", "акселерометр в коридоре [%.0f,%.0f] у %.0f%% точек (< %.0f%%)", AccMinMS2, AccMaxMS2, share*100, (1-AccOutlierShare)*100)
	}
	if pathM >= MinMovingPathM {
		if std := stdev(vals); std < AccStdMin {
			return reject("sensors_static", "std(acc)=%.3f < %.2f — телефон не движется", std, AccStdMin)
		}
	}
	return nil
}

// checkGyroMag — модули гироскопа/магнитометра присутствуют и не константны.
func checkGyroMag(tr []model.SensorSample) error {
	gyros := make([]float64, len(tr))
	mags := make([]float64, len(tr))
	for i, p := range tr {
		gyros[i] = p.GyroM
		mags[i] = p.MagM
	}
	if std(gyros) < GyroMagStdMin || std(mags) < GyroMagStdMin {
		return reject("sensors_static", "гироскоп/магнитометр константны (телефон/стрим неподвижен)")
	}
	return nil
}

// checkHeading — heading_deg ∈ [0,360) (валидность диапазона). Поворот за
// шаг НЕ гейтится (полевой баг 29.12, 16:58 MSK: честная ходьба ловила
// 422 trace_heading «поворот 178° за шаг 9 > 150°»): на шаге 250 мс пешеход
// смещается ~0.3–0.7 м — меньше шума GPS (±5–15 м), поэтому Position.heading
// (bearing двух последних фиксов) между соседними точками — почти случайный
// угол, а легитимный разворот на тропе (180°) превышал бы ЛЮБОЙ порог <180°
// (порог уже поднимали 60°→150° — не помогло). Подделка heading читеру
// ничего не даёт: геометрия трассы (скачки >60 м, средняя скорость окна,
// путь ≥5 м), акселерометр (коридор + std), gyro/mag, TEE, nullifier и
// replay остаются; HeadingDeg — телеметрия профиля движения.
func checkHeading(tr []model.SensorSample) error {
	for i, p := range tr {
		if p.HeadingDeg < 0 || p.HeadingDeg >= 360 {
			return reject("trace_heading", "heading %.1f вне [0,360) в точке %d", p.HeadingDeg, i)
		}
	}
	return nil
}

// stdev — стандартное отклонение (несмещённое не требуется: совокупность точек).
func stdev(v []float64) float64 {
	if len(v) < 2 {
		return 0
	}
	return math.Sqrt(variance(v))
}

func variance(v []float64) float64 {
	n := float64(len(v))
	sum := 0.0
	for _, x := range v {
		sum += x
	}
	mean := sum / n
	ss := 0.0
	for _, x := range v {
		ss += (x - mean) * (x - mean)
	}
	return ss / n
}

func std(v []float64) float64 { return stdev(v) }

func finite(f float64) bool {
	return !math.IsNaN(f) && !math.IsInf(f, 0)
}
