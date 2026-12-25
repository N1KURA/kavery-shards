// Package anticheat — Anti-cheat Service MVP-1 (ТЗ v1.1, раздел 3.5):
// оценка фрода, флаги, репутация, теневой бан при ≥3 флагах.
package anticheat

import (
        "math"

        "shards/internal/geo"
        "shards/internal/model"
)

// Пороги (ТЗ 3.5 + физика ТЗ 1.2: пешеходные зоны).
const (
        VMaxMS           = 25.0 // «телепортация»: > v_max × dt (оставляем запас на GPS-шум)
        MaxSpeedMS       = 11.0 // бег: свыше — спавн недостижим пешком, это сигнал
        SmoothHeadingVar = 0.5  // «слишком гладкая траектория»: дисперсия поворотов
        FlagsToShadowBan = 3    // ≥3 флагов → теневой бан
)

// Result — результат проверки.
type Result struct {
        Score float64  `json:"score"` // 0..1, 0 = чисто
        Flags []string `json:"flags"`
}

// Checker — состояние на одного игрока (последняя аттестация передаётся из сервиса).
type Checker struct{}

// Check — сквозной фрод-скан аттестации.
// last — последняя не-отклонённая аттестация игрока (может быть nil),
// ip — IP запроса, ipDevices — число разных device_id с этого IP за час.
func (Checker) Check(
        user *model.User,
        a *model.Attestation,
        last *model.Attestation,
        ipDevices int,
) Result {
        var res Result
        res.Flags = appendFlag(res.Flags, checkSensorTrace(a.SensorTrace)...)

        if last != nil {
                dt := a.Timestamp.Sub(last.Timestamp).Seconds()
                if dt > 0 {
                        d := geo.DistanceM(last.Point, a.Point)
                        if d > VMaxMS*dt {
                                res.Flags = appendFlag(res.Flags, "teleport")
                        }
                }
        }

        if ipDevices >= 8 {
                res.Flags = appendFlag(res.Flags, "many_devices_per_ip")
        }

        res.Score = math.Min(1, float64(len(res.Flags))*0.34)
        return res
}

// checkSensorTrace — непрерывность (dist ≤ 2 м/с × dt) и согласованность
// датчиков: |a|≈9.8±3, gyro < 6 рад/с, магнит 20–90 мкТл (земля + быт).
func checkSensorTrace(trace []model.SensorSample) (flags []string) {
        if len(trace) < 3 {
                return []string{"sensor_trace_too_short"}
        }
        smooth := true
        prevHead := trace[0].Heading
        for i := 1; i < len(trace); i++ {
                cur, prev := trace[i], trace[i-1]
                dt := cur.T - prev.T
                if dt <= 0 {
                        return []string{"sensor_trace_time_backwards"}
                }
                d := geo.DistanceM(model.GeoPoint{Lat: prev.Lat, Lng: prev.Lng},
                        model.GeoPoint{Lat: cur.Lat, Lng: cur.Lng})
                if d > 2.0*dt {
                        return []string{"sensor_trace_discontinuous"}
                }
                if cur.AccM < 6.0 || cur.AccM > 13.0 {
                        flags = appendFlag(flags, "accelerometer_unplausible")
                }
                if cur.GyroM > 6.0 {
                        flags = appendFlag(flags, "gyro_unplausible")
                }
                if cur.MagM > 0 && (cur.MagM < 15 || cur.MagM > 120) {
                        flags = appendFlag(flags, "magnetometer_unplausible")
                }
                if math.Abs(headDelta(prevHead, cur.Heading)) > 1.0 {
                        smooth = false
                }
                prevHead = cur.Heading
        }
        if smooth && len(trace) >= 6 {
                // Идеально прямая трасса из ≥6 точек — симулятор (ТЗ 3.5).
                flags = appendFlag(flags, "trajectory_too_smooth")
        }
        return flags
}

func headDelta(a, b float64) float64 {
        d := math.Mod(b-a, 360)
        if d > 180 {
                d -= 360
        }
        if d < -180 {
                d += 360
        }
        return d
}

func appendFlag(flags []string, fs ...string) []string {
        for _, f := range fs {
                found := false
                for _, e := range flags {
                        if e == f {
                                found = true
                                break
                        }
                }
                if !found {
                        flags = append(flags, f)
                }
        }
        return flags
}

// ShouldShadowBan — правило ≥3 флагов (ТЗ 3.5).
func ShouldShadowBan(flags []string) bool { return len(flags) >= FlagsToShadowBan }

// ReputationDelta — изменение репутации за аттестацию.
func ReputationDelta(flags []string) int {
        if len(flags) == 0 {
                return 1
        }
        return -5 * len(flags)
}
