// Package anticheat — флаги попыток, порог теневого бана и хеш
// идентификаторов для журналов (ТЗ античит п.5.11/п.7).
//
// Проверка трассы движения вынесена в tracecheck (12–20 точек, GPS-
// геометрия, датчики); здесь — учёт malicious-попыток: ≥3 флагов →
// теневой бан (скан/аттестации 403, баланс не растёт, выплаты заморожены).
package anticheat

// FlagsToShadowBan — порог теневого бана (ТЗ п.7): ≥3 флагов.
const FlagsToShadowBan = 3

// appendFlag — добавить флаг без дубликатов.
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
