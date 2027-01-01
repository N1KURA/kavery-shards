package api

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"log"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"shards/internal/anticheat"
	"shards/internal/attestation"
	"shards/internal/challenge"
	"shards/internal/geo"
	"shards/internal/model"
	"shards/internal/spawn"
	"shards/internal/tee"
)

// scanTeleportFlagDistM — прыжок последней подтверждённой позиции дальше
// которого (м) скан-телепорт считается однозначным и ставит флаг. Прыжки
// короче — отказ 422 БЕЗ флага: Wi-Fi/сотовый фикс может «прыгнуть» на
// сотни метров — километры при заявленной точности ≤30 м, и шум GPS не
// должен банить (полевой баг 29.12: 3×«Повторить» → 3×teleport → теневой
// бан; родственник impossible_speed 16b8e2f и no_movement 97f0436).
// Награду это не открывает: без честной трассы payout невозможен
// (tracecheck: teleport/too_far/датчики, ТЗ п.5.5–5.7).
const scanTeleportFlagDistM = 5000.0

// ── Auth (ТЗ 3.3 + античит п.2: регистрация только с TEE-аттестацией) ──

type registerRequest struct {
	DeviceID          string             `json:"device_id"`
	DeviceAttestation *model.DeviceProof `json:"device_attestation"`
	KaveryAddress     string             `json:"kavery_address"` // опционально: привязка кошелька Kavery при регистрации
}

func (d *Deps) authRefresh(w http.ResponseWriter, r *http.Request) {
	var req struct {
		RefreshToken string `json:"refresh_token"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	tk, err := d.Auth.Refresh(req.RefreshToken)
	if err != nil {
		writeErr(w, http.StatusUnauthorized, err)
		return
	}
	writeJSON(w, http.StatusOK, tk)
}

func (d *Deps) authRegister(w http.ResponseWriter, r *http.Request) {
	var req registerRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if req.KaveryAddress != "" && !ValidKaveryAddress(req.KaveryAddress) {
		writeErr(w, http.StatusBadRequest, errStr("kavery_address: ожидается 0x + 40 hex-символов"))
		return
	}
	// TEE-аттестация обязательна (ТЗ п.2): challenge (kind=register) +
	// цепочка Google Hardware Attestation + подпись.
	ch, res, err := d.verifyDeviceProof(r, req.DeviceID, challenge.KindRegister, req.DeviceAttestation)
	if err != nil {
		writeErrCode(w, err)
		return
	}
	_ = ch
	tk, err := d.Auth.Register(req.DeviceID, res.KeyFingerprint, newUUIDFn)
	if err != nil {
		code := http.StatusBadRequest
		msg := err.Error()
		if strings.HasPrefix(msg, "device_attestation_required") {
			code = http.StatusForbidden
		}
		writeJSON(w, code, map[string]string{"error": msg})
		return
	}
	// Привязка кошелька при регистрации (если адрес передан).
	if req.KaveryAddress != "" && tk.User != nil && tk.User.KaveryAddress != req.KaveryAddress {
		if u, err := d.Store.UserByID(tk.User.ID); err == nil {
			u.KaveryAddress = req.KaveryAddress
			if err := d.Store.UpdateUser(u); err == nil {
				tk.User = u
			}
		}
	}
	d.Metrics.inc("registered")
	writeJSON(w, http.StatusOK, tk)
}

// teeCode — машиночитаемый код ошибки TEE-верификации (ТЗ п.2/п.9).
func teeCode(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, tee.ErrTEERequired):
		return "tee_required"
	case errors.Is(err, tee.ErrApkCertMismatch):
		return "apk_cert_mismatch"
	case errors.Is(err, tee.ErrPackageMismatch):
		return "apk_package_mismatch"
	case errors.Is(err, tee.ErrChallenge):
		return "bad_device_attestation"
	case errors.Is(err, tee.ErrSignature):
		return "bad_device_attestation"
	case errors.Is(err, tee.ErrBootUnverified):
		return "boot_unverified"
	case errors.Is(err, tee.ErrRootUnknown):
		return "bad_device_attestation"
	case errors.Is(err, tee.ErrBadCertificate), errors.Is(err, tee.ErrEmptyChain):
		return "bad_device_attestation"
	}
	return "bad_device_attestation"
}

// verifyDeviceProof — общая проверка device_attestation регистрации
// (challenge kind=register + цепочка + подпись). Возвращает потреблённый
// challenge и результат верификации.
func (d *Deps) verifyDeviceProof(r *http.Request, deviceID string, kind challenge.Kind, proof *model.DeviceProof) (*challenge.Challenge, *tee.Result, error) {
	if proof == nil || len(proof.CertChain) == 0 {
		return nil, nil, &codeErr{code: "device_attestation_required", status: http.StatusForbidden,
			msg: "device_attestation_required: требуется TEE-аттестация устройства"}
	}
	ch, err := d.Challenges.ConsumeValid(proof.ChallengeID, kind, "", "")
	if err != nil {
		return nil, nil, &codeErr{code: "challenge_invalid", status: http.StatusForbidden,
			msg: "challenge_invalid: " + err.Error()}
	}
	if ch.DeviceID != deviceID {
		return nil, nil, &codeErr{code: "challenge_invalid", status: http.StatusForbidden,
			msg: "challenge_invalid: challenge выдан другому device_id"}
	}
	payload := proof.PayloadHashHex
	res, err := d.Tee.Verify(proof.CertChain, proof.SignatureBase64, ch.Nonce, payload)
	if err != nil {
		return nil, nil, &codeErr{code: teeCode(err), status: http.StatusForbidden,
			msg: err.Error()}
	}
	return ch, res, nil
}

// ── Device challenge / proof (ТЗ п.2.1, п.9) ──

// deviceChallenge — POST /api/v1/device/challenge: одноразовый challenge
// (TTL 60 с) для генерации TEE-ключа. Без JWT — kind=register (привязка к
// device_id). С JWT и kind=device_proof — привязка к пользователю (для скана).
func (d *Deps) deviceChallenge(w http.ResponseWriter, r *http.Request) {
	var req struct {
		DeviceID string `json:"device_id"`
		Kind     string `json:"kind"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	kind := challenge.KindRegister
	userID := ""
	if strings.EqualFold(strings.TrimSpace(req.Kind), string(challenge.KindDeviceProof)) {
		// device_proof: только с JWT (привязан к пользователю).
		tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		uid, err := d.Auth.ParseAccess(tok)
		if err != nil {
			writeErrCode(w, &codeErr{code: "device_proof_challenge_requires_auth", status: http.StatusUnauthorized,
				msg: "device_proof challenge требует JWT (kind=device_proof)"})
			return
		}
		kind = challenge.KindDeviceProof
		userID = uid
	} else {
		if err := validDeviceUUID(req.DeviceID); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
	}
	_, out, err := d.Challenges.IssueOut(kind, userID, "", req.DeviceID)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	d.Metrics.inc("challenge")
	writeJSON(w, http.StatusCreated, out)
}

// deviceProof — POST /api/v1/device/proof (JWT): предпроверка подписи
// зарегистрированным TEE-ключом (challenge НЕ потребляется — он будет
// потреблён сканом/аттестацией). Полезно клиенту для preflight.
func (d *Deps) deviceProof(w http.ResponseWriter, r *http.Request, userID string) {
	var proof model.DeviceProof
	if err := decode(r, &proof); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	if proof.ChallengeID == "" || len(proof.CertChain) == 0 {
		writeErrCode(w, &codeErr{code: "device_proof_required", status: http.StatusForbidden,
			msg: "device_proof_required: нужны challenge_id и цепочка сертификатов"})
		return
	}
	u, err := d.Store.UserByID(userID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if u.ShadowBan {
		writeErrCode(w, &codeErr{code: "shadowbanned", status: http.StatusForbidden,
			msg: "shadowbanned: сканы и аттестации не принимаются"})
		return
	}
	ch, err := d.Challenges.CheckValid(proof.ChallengeID, challenge.KindDeviceProof, userID, "")
	if err != nil {
		writeErrCode(w, &codeErr{code: "challenge_invalid", status: http.StatusForbidden,
			msg: "challenge_invalid: " + err.Error()})
		return
	}
	// Подпись зарегистрированным ключом: цепочка обязана пройти полностью
	// (TEE/APK/подпись), ТЗ п.2.
	if _, err := d.Tee.Verify(proof.CertChain, proof.SignatureBase64, ch.Nonce, proof.PayloadHashHex); err != nil {
		writeErrCode(w, &codeErr{code: teeCode(err), status: http.StatusForbidden, msg: err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"verified": true})
}

func validDeviceUUID(s string) error {
	if len(s) != 36 || s[14] != '4' || s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
		return errStr("device_id: ожидается UUID v4")
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			continue
		}
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !ok {
			return errStr("device_id: ожидается UUID v4")
		}
	}
	return nil
}

// ── User Service (ТЗ 3.4) ──

func (d *Deps) me(w http.ResponseWriter, r *http.Request, userID string) {
	u, err := d.Store.UserByID(userID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (d *Deps) meSettings(w http.ResponseWriter, r *http.Request, userID string) {
	var req struct {
		RadarRadiusM int `json:"radar_radius_m"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	// ТЗ 3.4: радиус радара 200–500 м.
	if req.RadarRadiusM < 200 || req.RadarRadiusM > 500 {
		writeErr(w, http.StatusBadRequest, errStr("radar_radius_m: допустимо 200–500"))
		return
	}
	u, err := d.Store.UserByID(userID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	u.Settings.RadarRadiusM = req.RadarRadiusM
	if err := d.Store.UpdateUser(u); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, u)
}

// meWallet — PATCH /api/v1/me/wallet: привязка адреса кошелька Kavery
// («0x» + 40 hex, проверяется по формату). Приватный ключ в приложение
// НЕ вводится и на сервер не передаётся — только публичный адрес,
// он используется для будущих выплат монет.
func (d *Deps) meWallet(w http.ResponseWriter, r *http.Request, userID string) {
	var req struct {
		KaveryAddress string `json:"kavery_address"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	addr := strings.TrimSpace(req.KaveryAddress)
	if !ValidKaveryAddress(addr) {
		writeErr(w, http.StatusBadRequest, errStr("kavery_address: ожидается 0x + 40 hex-символов"))
		return
	}
	u, err := d.Store.UserByID(userID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	u.KaveryAddress = addr
	if err := d.Store.UpdateUser(u); err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	// Выплаты KERY: при появлении/смене адреса все pending_address-выплаты
	// игрока получают адрес и становятся queued. Хук необязателен
	// (выплаты отключены, если PAYOUT_KEY_HEX не задан).
	if d.OnWalletBound != nil {
		d.OnWalletBound(userID, addr)
	}
	writeJSON(w, http.StatusOK, u)
}

// ValidKaveryAddress — формат адреса Kavery: «0x» + ровно 40 hex-символов.
func ValidKaveryAddress(s string) bool {
	if len(s) != 42 || s[0] != '0' || s[1] != 'x' {
		return false
	}
	for _, c := range s[2:] {
		ok := (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
		if !ok {
			return false
		}
	}
	return true
}

// touchHeatmap — отметка игрока в heatmap активных (ТЗ 5: heatmap:active_users).
// Сырые координаты не хранятся и не логируются: в кэш попадает только
// квантованная ячейка ~1 км (см. cache.HeatmapTouch). Ошибки некритичны.
func (d *Deps) touchHeatmap(userID string, p model.GeoPoint) {
	if d.Cache == nil {
		return
	}
	_ = d.Cache.HeatmapTouch(userID, p)
}

func (d *Deps) meAttestations(w http.ResponseWriter, r *http.Request, userID string) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 20)
	offset := atoiDefault(r.URL.Query().Get("offset"), 0)
	atts, err := d.Store.AttestationsByUser(userID, limit, offset)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"attestations": atts})
}

// ── Spawns (ТЗ 3.1 + античит п.4: персональные спавны, device_proof,
// лимиты/cooldown) ──

// scanRequest — тело POST /api/v1/spawns/scan (ТЗ п.9).
type scanRequest struct {
	Location     *scanLocation      `json:"location"`
	DeviceProof  *model.DeviceProof `json:"device_proof"`
	MockDetected bool               `json:"mock_detected"`
	// Совместимость со старым плоским форматом (без device_proof всё
	// равно будет 403 device_proof_required — ТЗ п.4).
	Lat float64 `json:"lat,omitempty"`
	Lng float64 `json:"lng,omitempty"`
}

type scanLocation struct {
	Lat         float64 `json:"lat"`
	Lng         float64 `json:"lng"`
	AccuracyM   float64 `json:"accuracy_m"`
	TimestampMS int64   `json:"timestamp_ms"`
}

// spawnScan — триггер персонального спавна. ТЗ п.4.3: JWT + валидный
// device_proof (TEE), GPS-гейты, анти-телепорт, лимит 1 активный спавн,
// cooldown 120 с, ≤1 скан/15 с, ≤20 спавнов/час на район, анти-кластер.
func (d *Deps) spawnScan(w http.ResponseWriter, r *http.Request, userID string) {
	var req scanRequest
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	u, err := d.Store.UserByID(userID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	// Теневой бан (ТЗ п.7): scan → 403 shadowbanned.
	if u.ShadowBan {
		writeErrCode(w, &codeErr{code: "shadowbanned", status: http.StatusForbidden,
			msg: "shadowbanned: сканы не принимаются"})
		return
	}
	now := time.Now()

	// ── device_proof обязателен (ТЗ п.4.3): TEE-подпись challenge ──
	if req.DeviceProof == nil || req.DeviceProof.ChallengeID == "" || len(req.DeviceProof.CertChain) == 0 {
		d.flagUser(u, "device_proof_required")
		writeErrCode(w, &codeErr{code: "device_proof_required", status: http.StatusForbidden,
			msg: "device_proof_required: требуется подпись TEE-ключом challenge /device/challenge"})
		return
	}
	if _, _, derr := d.scanDeviceProof(u, req.DeviceProof); derr != nil {
		writeErrCode(w, derr)
		return
	}

	// ── location: валидность, точность, свежесть (ТЗ п.4.3) ──
	loc := req.Location
	if loc == nil {
		// Старый плоский формат: точность неизвестна → гейт точности.
		loc = &scanLocation{Lat: req.Lat, Lng: req.Lng, AccuracyM: -1, TimestampMS: now.UnixMilli()}
	}
	if math.IsNaN(loc.Lat) || math.IsInf(loc.Lat, 0) || math.IsNaN(loc.Lng) || math.IsInf(loc.Lng, 0) ||
		loc.Lat < -90 || loc.Lat > 90 || loc.Lng < -180 || loc.Lng > 180 {
		writeErrCode(w, &codeErr{code: "gps_invalid", status: 422, msg: "gps_invalid: координаты вне диапазона"})
		return
	}
	if loc.AccuracyM < 0 || loc.AccuracyM > 30 {
		writeErrCode(w, &codeErr{code: "gps_inaccurate", status: 422,
			msg: "gps_inaccurate: точность GPS должна быть ≤30 м"})
		return
	}
	if loc.TimestampMS <= 0 || now.UnixMilli()-loc.TimestampMS > 10_000 {
		writeErrCode(w, &codeErr{code: "gps_stale", status: 422,
			msg: "gps_stale: timestamp локации старше 10 с"})
		return
	}
	// ── mock_detected: поле клиента — не доказательство, но true → отказ ──
	if req.MockDetected || req.DeviceProof.MockDetected {
		d.flagUser(u, "mock_location")
		writeErrCode(w, &codeErr{code: "mock_location", status: 422,
			msg: "mock_location: обнаружена подмена геолокации"})
		return
	}
	// ── активный спавн уже есть → 409 с возвратом текущего (ТЗ п.4.3) ──
	// Проверка ДО анти-телепорта: повторный скан с активным осколком —
	// штатное действие клиента (обновление радара/«Повторить») и не должно
	// оцениваться античитом. Полевой баг 29.12: честный игрок с активным
	// осколком и прыгнувшим Wi-Fi-фиксом получал 422 teleport вместо 409
	// и уходил в теневой бан за три нажатия «Повторить».
	if active, err := d.Store.ActiveSpawnsByUser(userID); err == nil && len(active) > 0 {
		cur := active[0]
		cur.SeedServer = ""
		writeJSON(w, http.StatusConflict, map[string]any{
			"error": "spawn_already_active: у игрока уже есть активный осколок",
			"code":  "spawn_already_active",
			"spawn": cur,
		})
		return
	}
	// ── анти-телепорт относительно последней подтверждённой позиции ──
	// Трёхступенчато (шум GPS не банит — см. scanTeleportFlagDistM):
	//   • прыжок в пределах суммарной точности фиксов +30 м — это шум GPS,
	//     скан проходит без отказа;
	//   • >30 м/с при прыжке ≤5 км — отказ 422 teleport БЕЗ флага
	//     (следующий хороший фикс пройдёт, как с impossible_speed);
	//   • прыжок >5 км (другой регион, как в e2e Москва→Нью-Йорк) —
	//     422 + флаг: однозначный телепорт.
	if d.Cache != nil {
		if prev, prevAcc, prevAt, ok := d.Cache.LastLocation(userID); ok {
			dt := now.Sub(prevAt).Seconds()
			if dt <= 0 {
				dt = 1
			}
			dist := geoDist(prev, model.GeoPoint{Lat: loc.Lat, Lng: loc.Lng})
			if dist > prevAcc+loc.AccuracyM+30 && dist/dt > 30.0 {
				if dist > scanTeleportFlagDistM {
					d.flagUser(u, "teleport")
				}
				writeErrCode(w, &codeErr{code: "teleport", status: 422,
					msg: "teleport: скорость к последней позиции >30 м/с"})
				return
			}
		}
	}
	// ── cooldown 120 с после claimed/expired (ТЗ п.4.3; предпроверка —
	// авторитетная проверка внутри Spawner.Create) ──
	if had, err := d.Store.HasSpawnSince(userID, now.Add(-spawn.SpawnCooldown)); err == nil && had {
		writeErrCode(w, &codeErr{code: "spawn_cooldown", status: http.StatusTooManyRequests,
			msg: "spawn_cooldown: cooldown между спавнами (120 с)"})
		return
	}
	// ── rate limit: не чаще 1 скана в 15 с (ТЗ п.4.3) ──
	if n, err := d.Cache.RateIncr("scan15:"+userID, 15*time.Second); err == nil && n > 1 {
		writeErrCode(w, &codeErr{code: "scan_rate_limit", status: http.StatusTooManyRequests,
			msg: "scan_rate_limit: не чаще 1 скана в 15 с"})
		return
	}

	// Игрок активен — отметка в heatmap.
	d.touchHeatmap(userID, model.GeoPoint{Lat: loc.Lat, Lng: loc.Lng})
	// Сервер сам выбирает точку в кольце 150–500 м (клиент координаты
	// спавна не задаёт, ТЗ п.4.3). Точность фикса уходит в выбор точки:
	// внешний радиус кольца уменьшается на 2×accuracy, чтобы реальное
	// расстояние не выходило за 500 м радара (полевой баг «точка за
	// пределами 500 м»).
	sp, err := d.Spawner.Create(userID, model.GeoPoint{Lat: loc.Lat, Lng: loc.Lng}, now, loc.AccuracyM)
	if err != nil {
		code := http.StatusInternalServerError
		cerr := ""
		switch {
		case errors.Is(err, spawn.ErrTooManyActive):
			code, cerr = http.StatusConflict, "spawn_already_active"
		case errors.Is(err, spawn.ErrCooldown):
			code, cerr = http.StatusTooManyRequests, "spawn_cooldown"
		case errors.Is(err, spawn.ErrDistrictLimit):
			code, cerr = http.StatusConflict, "district_limit"
		case errors.Is(err, spawn.ErrNoCandidates):
			code, cerr = http.StatusConflict, "no_candidates"
		}
		if cerr != "" {
			writeJSON(w, code, map[string]string{"error": err.Error(), "code": cerr})
			return
		}
		writeErr(w, code, err)
		return
	}
	d.Metrics.inc("spawn")
	if d.Hub != nil {
		d.Hub.PublishSpawnNew(userID, sp, 0)
	}
	// device_proof challenge потребляется ТОЛЬКО успешным сканом
	// (одноразовость, ТЗ п.4.3).
	if _, cerr := d.Challenges.ConsumeValid(req.DeviceProof.ChallengeID, challenge.KindDeviceProof, userID, ""); cerr != nil {
		writeErrCode(w, &codeErr{code: "device_proof_invalid", status: http.StatusForbidden,
			msg: "device_proof_invalid: challenge уже использован"})
		return
	}
	// Последняя подтверждённая позиция — точка скана (анти-телепорт).
	if d.Cache != nil {
		_ = d.Cache.RememberLocation(userID, model.GeoPoint{Lat: loc.Lat, Lng: loc.Lng}, loc.AccuracyM, now)
	}
	// seed_server скрыт до раскрытия (ТЗ 3.1 п.7).
	sp.SeedServer = ""
	writeJSON(w, http.StatusCreated, sp)
}

// scanDeviceProof — проверка device_proof скана: свежая TEE-аттестация
// устройства (полная цепочка до корня Google, ТЗ п.2.1) на challenge
// kind=device_proof, выданный этому пользователю.
func (d *Deps) scanDeviceProof(u *model.User, proof *model.DeviceProof) (*challenge.Challenge, *tee.Result, error) {
	ch, err := d.Challenges.CheckValid(proof.ChallengeID, challenge.KindDeviceProof, u.ID, "")
	if err != nil {
		d.flagUser(u, "device_proof_required")
		return nil, nil, &codeErr{code: "device_proof_invalid", status: http.StatusForbidden,
			msg: "device_proof_invalid: " + err.Error()}
	}
	res, verr := d.Tee.Verify(proof.CertChain, proof.SignatureBase64, ch.Nonce, proof.PayloadHashHex)
	if verr != nil {
		d.flagUser(u, "bad_device_attestation")
		return nil, nil, &codeErr{code: teeCode(verr), status: http.StatusForbidden, msg: verr.Error()}
	}
	// Привязка ключа обновляется свежей TEE-аттестацией (ТЗ п.2.2:
	// «подписи тем же ключом или свежей TEE-аттестацией»; новый ключ
	// на каждый challenge — ТЗ п.2.1).
	u.DeviceKeyFP = res.KeyFingerprint
	_ = d.Store.UpdateUser(u)
	return ch, res, nil
}

// flagUser — инкремент флага попытки (ТЗ п.4.4/п.7) с сохранением профиля.
func (d *Deps) flagUser(u *model.User, reason string) {
	if d.Flagger == nil {
		return
	}
	d.Flagger.AddFlag(u, reason)
	_ = d.Store.UpdateUser(u)
}

func (d *Deps) spawnsNearby(w http.ResponseWriter, r *http.Request, userID string) {
	q := r.URL.Query()
	lat, _ := strconv.ParseFloat(q.Get("lat"), 64)
	lng, _ := strconv.ParseFloat(q.Get("lng"), 64)
	radius := atofDefault(q.Get("radius"), 500)
	if radius < 100 {
		radius = 100
	}
	if radius > 2000 {
		radius = 2000
	}
	// Радар = активность: отметка в heatmap активных игроков.
	d.touchHeatmap(userID, model.GeoPoint{Lat: lat, Lng: lng})
	// ТЗ п.4.2: ТОЛЬКО спавны текущего пользователя — чужие координаты
	// не раскрываются.
	list, err := d.Store.ActiveSpawnsByUserInRadius(userID, model.GeoPoint{Lat: lat, Lng: lng}, radius)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	for _, sp := range list {
		sp.SeedServer = ""
	}
	writeJSON(w, http.StatusOK, map[string]any{"spawns": list})
}

func (d *Deps) spawnGet(w http.ResponseWriter, r *http.Request, userID string) {
	sp, err := d.Store.SpawnByID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if !spawnOwnedBy(sp, userID) {
		// Чужой спавн: не раскрываем даже факт существования.
		writeErr(w, http.StatusNotFound, errStr("осколок не найден"))
		return
	}
	if sp.Status == model.SpawnStatusActive {
		sp.SeedServer = "" // не раскрыт
	}
	writeJSON(w, http.StatusOK, sp)
}

// spawnVerify — публичная проверка commit-reveal (ТЗ 3.1 п.7, ТЗ 9.3):
// seed_final пересчитывается из seed_server и seed_player, точка
// воспроизводится третьей стороной. Только владелец (персональный спавн).
func (d *Deps) spawnVerify(w http.ResponseWriter, r *http.Request, userID string) {
	sp, err := d.Store.SpawnByID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if !spawnOwnedBy(sp, userID) {
		writeErr(w, http.StatusNotFound, errStr("осколок не найден"))
		return
	}
	revealed := sp.SeedServer != "" && sp.Status != model.SpawnStatusActive
	writeJSON(w, http.StatusOK, map[string]any{
		"spawn_id":         sp.ID,
		"seed_server_hash": sp.SeedServerHash,
		"seed_server":      orNull(sp.SeedServer, revealed),
		"seed_final":       sp.SeedFinal,
		"point":            sp.Point,
		"revealed":         revealed,
		"note":             "seed_final = SHA256(seed_server + seed_player); точка — детерминированный взвешенный выбор по seed_final (ТЗ 3.1 п.5)",
	})
}

// spawnOwnedBy — спавн принадлежит игроку (UserID новых; CreatedBy —
// совместимость со старыми записями до миграции).
func spawnOwnedBy(sp *model.Spawn, userID string) bool {
	if sp.UserID != "" {
		return sp.UserID == userID
	}
	return sp.CreatedBy == userID
}

// ── Attestations (ТЗ п.5) ──

func (d *Deps) attest(w http.ResponseWriter, r *http.Request, userID string) {
	var req attestation.Request
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	ip := clientIP(r)
	_ = d.Tracker.Register(ip, userID) // «много устройств с одного IP» — журнал
	res, err := d.Att.Submit(userID, req, ip)
	if err != nil {
		d.Metrics.inc("att_rej")
		// Флаги malicious-причин проставлены внутри Submit.
		// Полевой лог 31.12 (12:24 MSK): в access-логе виден только
		// «POST /attestations 422 100ms» — без причины не понять, что
		// отклонено (gps-гейт/no_movement/too_far/…). Пишем код отказа
		// явно; user_id заменён uid_hash (ТЗ п.7), координат в текстах
		// ошибок tracecheck нет — только расстояния/точность/скорости.
		log.Printf("[attestation] reject: status=%d code=%s uid_hash=%s ip=%s: %s",
			attestation.HTTPStatus(err), attestation.CodeOf(err),
			anticheat.UIDHash(userID), ip, err.Error())
		writeAttErr(w, err)
		return
	}
	d.Metrics.inc("att_ok")
	writeJSON(w, http.StatusCreated, res)
}

// attestationChallenge — POST /api/v1/attestations/challenge (JWT,
// ТЗ п.5.1/п.9): одноразовый challenge, привязанный к user+spawn; сбор
// трассы клиент запускает ПОСЛЕ его получения.
func (d *Deps) attestationChallenge(w http.ResponseWriter, r *http.Request, userID string) {
	var req struct {
		SpawnID string `json:"spawn_id"`
	}
	if err := decode(r, &req); err != nil {
		writeErr(w, http.StatusBadRequest, err)
		return
	}
	u, err := d.Store.UserByID(userID)
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if u.ShadowBan {
		writeErrCode(w, &codeErr{code: "shadowbanned", status: http.StatusForbidden,
			msg: "shadowbanned: аттестации не принимаются"})
		return
	}
	sp, err := d.Store.SpawnByID(req.SpawnID)
	if err != nil {
		writeErr(w, http.StatusNotFound, errStr("осколок не найден"))
		return
	}
	if !spawnOwnedBy(sp, userID) {
		writeErrCode(w, &codeErr{code: "foreign_spawn", status: http.StatusForbidden,
			msg: "foreign_spawn: осколок выдан другому игроку"})
		return
	}
	_, out, err := d.Challenges.IssueOut(challenge.KindAttestation, userID, req.SpawnID, "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	d.Metrics.inc("challenge")
	writeJSON(w, http.StatusCreated, out)
}

func (d *Deps) attGet(w http.ResponseWriter, r *http.Request, userID string) {
	a, err := d.Store.AttestationByID(r.PathValue("id"))
	if err != nil {
		writeErr(w, http.StatusNotFound, err)
		return
	}
	if a.UserID != userID {
		// Чужая аттестация: только статус (ТЗ 9.4: без координат).
		writeJSON(w, http.StatusOK, map[string]any{"id": a.ID, "status": a.Status})
		return
	}
	writeJSON(w, http.StatusOK, a)
}

// ── Chain (ТЗ раздел 6: GET /api/v1/chain/batches?limit=20) ──

func (d *Deps) chainBatches(w http.ResponseWriter, r *http.Request, userID string) {
	limit := atoiDefault(r.URL.Query().Get("limit"), 20)
	batches, err := d.Batches(limit)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"batches": batches})
}

// seasonGoal — GET /api/v1/season/goal: кооп-цель сезона (ТЗ 4.1 п.5).
// Контракт ответа НЕ меняется (ТЗ «не трогать»).
func (d *Deps) seasonGoal(w http.ResponseWriter, r *http.Request, userID string) {
	collected, err := d.Store.CountAttestations("")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	mine, err := d.Store.CountAttestationsByUser(userID, "")
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err)
		return
	}
	goal := d.SeasonGoal
	if goal <= 0 {
		goal = 1000
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"goal":      goal,
		"collected": collected,
		"me":        mine,
	})
}

// ── утилиты ──

// codeErr — ошибка с машиночитаемым кодом и HTTP-статусом.
type codeErr struct {
	code   string
	status int
	msg    string
}

func (e *codeErr) Error() string { return e.msg }

// writeErrCode — ответ {"error": msg, "code": code}.
func writeErrCode(w http.ResponseWriter, err error) {
	status := http.StatusForbidden
	code := ""
	msg := err.Error()
	if ce, ok := err.(*codeErr); ok {
		status, code, msg = ce.status, ce.code, ce.msg
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": msg, "code": code})
}

// writeAttErr — ответ для ошибок attestation.Service (Error с Code/HTTP).
func writeAttErr(w http.ResponseWriter, err error) {
	status := attestation.HTTPStatus(err)
	code := attestation.CodeOf(err)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": err.Error(), "code": code})
}

// geoDist — расстояние по гаверсинусу (м).
func geoDist(a, b model.GeoPoint) float64 {
	return geo.DistanceM(a, b)
}

func atoiDefault(s string, def int) int {
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return def
	}
	return v
}

func atofDefault(s string, def float64) float64 {
	if s == "" {
		return def
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return def
	}
	return v
}

func orNull(s string, _ bool) *string {
	if s == "" {
		return nil
	}
	return &s
}

// newUUIDFn — UUID v4 по RFC 4122 (crypto/rand), ТЗ 3.3.
func NewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand не падает в POSIX-средах; на случай потери энтропии —
		// детерминированный fallback по времени.
		t := time.Now().UnixNano()
		for i := range b {
			b[i] = byte(t >> (uint(i%8) * 8))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40 // версия 4
	b[8] = (b[8] & 0x3f) | 0x80 // вариант RFC 4122
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

// newUUIDFn — ссылка для передачи в сервисы.
var newUUIDFn = NewUUID
