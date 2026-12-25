package api

import (
        "crypto/rand"
        "encoding/hex"
        "errors"
        "net/http"
        "strconv"
        "time"

        "shards/internal/attestation"
        "shards/internal/model"
        "shards/internal/spawn"
)

// ── Auth (ТЗ 3.3, раздел 6) ──

func (d *Deps) authRegister(w http.ResponseWriter, r *http.Request) {
        var req struct {
                DeviceID          string `json:"device_id"`
                DeviceAttestation string `json:"device_attestation"`
        }
        if err := decode(r, &req); err != nil {
                writeErr(w, http.StatusBadRequest, err)
                return
        }
        tk, err := d.Auth.Register(req.DeviceID, req.DeviceAttestation, newUUIDFn)
        if err != nil {
                writeErr(w, http.StatusBadRequest, err)
                return
        }
        d.Metrics.inc("registered")
        writeJSON(w, http.StatusOK, tk)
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

// ── Spawns (ТЗ 3.1, раздел 6) ──

// spawnScan — триггер спавна для игрока (ТЗ 1.1: «игрок в сети → рядом
// спавнится осколок»). MVP-1: игрок отправляет точку, сервер прогоняет
// алгоритм 3.1 (кольцо, фильтры, commit-reveal).
func (d *Deps) spawnScan(w http.ResponseWriter, r *http.Request, userID string) {
        var req struct {
                Lat float64 `json:"lat"`
                Lng float64 `json:"lng"`
        }
        if err := decode(r, &req); err != nil {
                writeErr(w, http.StatusBadRequest, err)
                return
        }
        if req.Lat < -90 || req.Lat > 90 || req.Lng < -180 || req.Lng > 180 {
                writeErr(w, http.StatusBadRequest, errStr("lat/lng вне диапазона"))
                return
        }
        sp, err := d.Spawner.Create(userID, model.GeoPoint{Lat: req.Lat, Lng: req.Lng}, time.Now())
        if err != nil {
                code := http.StatusInternalServerError
                switch {
                case errors.Is(err, spawn.ErrTooManyActive), errors.Is(err, spawn.ErrDistrictLimit),
                        errors.Is(err, spawn.ErrNoCandidates):
                        code = http.StatusConflict
                }
                writeErr(w, code, err)
                return
        }
        d.Metrics.inc("spawn")
        if d.Hub != nil {
                d.Hub.PublishSpawnNew(userID, sp, 0)
        }
        // seed_server скрыт до раскрытия (ТЗ 3.1 п.7).
        sp.SeedServer = ""
        writeJSON(w, http.StatusCreated, sp)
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
        list, err := d.Store.ActiveSpawnsInRadius(model.GeoPoint{Lat: lat, Lng: lng}, radius)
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
        if sp.Status == model.SpawnStatusActive {
                sp.SeedServer = "" // не раскрыт
        }
        writeJSON(w, http.StatusOK, sp)
}

// spawnVerify — публичная проверка commit-reveal (ТЗ 3.1 п.7, ТЗ 9.3):
// seed_final пересчитывается из seed_server и seed_player, точка
// воспроизводится третьей стороной.
func (d *Deps) spawnVerify(w http.ResponseWriter, r *http.Request, userID string) {
        sp, err := d.Store.SpawnByID(r.PathValue("id"))
        if err != nil {
                writeErr(w, http.StatusNotFound, err)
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

// ── Attestations (ТЗ 3.2, раздел 6) ──

func (d *Deps) attest(w http.ResponseWriter, r *http.Request, userID string) {
        var req attestation.Request
        if err := decode(r, &req); err != nil {
                writeErr(w, http.StatusBadRequest, err)
                return
        }
        ip := clientIP(r)
        devices := d.Tracker.Register(ip, userID)
        res, err := d.Att.Submit(userID, req, ip, devices)
        if err != nil {
                d.Metrics.inc("att_rej")
                writeErr(w, http.StatusUnprocessableEntity, err)
                return
        }
        d.Metrics.inc("att_ok")
        writeJSON(w, http.StatusCreated, res)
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

// ── утилиты ──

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
