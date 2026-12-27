// Package api — HTTP-интерфейс MVP-1 (ТЗ v1.1, раздел 6): auth, user,
// spawns, attestations, chain, ws, health, metrics.
package api

import (
        "encoding/json"
        "log"
        "net/http"
        "strings"
        "sync"
        "time"

        "shards/internal/attestation"
        "shards/internal/auth"
        "shards/internal/spawn"
        "shards/internal/store"
        "shards/internal/ws"
)

// Deps — зависимости роутера.
type Deps struct {
        Auth    *auth.Service
        Spawner *spawn.Service
        Att     *attestation.Service
        Hub     *ws.Hub
        Store   store.Store
        Cache   store.Cache // heatmap активных игроков (memory/Redis), ТЗ 5
        Batches func(limit int) (any, error)
        // SeasonGoal — цель кооп-цели сезона (SEASON_GOAL, по умолчанию 1000):
        // «Город собрал X / N» в профиле (GET /api/v1/season/goal).
        SeasonGoal int
        // OnWalletBound — хук выплат KERY (payout.Service.QueueForAddress):
        // при появлении/смене адреса кошелька все pending_address-выплаты
        // игрока переводятся в queued. Nil — выплаты отключены.
        OnWalletBound func(userID, address string)
        Metrics    *Metrics
        Tracker    *ipTracker // «много устройств с одного IP» (ТЗ 3.5)
}

// Metrics — счётчики в формате Prometheus (text/plain).
type Metrics struct {
        mu              sync.Mutex
        registered      int
        attOK, attRej   int
        spawnsCreated   int
        batchesSent     int
        batchesIncluded int
}

func (m *Metrics) inc(kind string) {
        m.mu.Lock()
        defer m.mu.Unlock()
        switch kind {
        case "registered":
                m.registered++
        case "att_ok":
                m.attOK++
        case "att_rej":
                m.attRej++
        case "spawn":
                m.spawnsCreated++
        case "batch_sent":
                m.batchesSent++
        case "batch_included":
                m.batchesIncluded++
        }
}

// Snapshot — текстовый снимок /metrics.
func (m *Metrics) Snapshot() string {
        m.mu.Lock()
        defer m.mu.Unlock()
        return "# HELP shards_registered_users players created\n" +
                "# TYPE shards_registered_users counter\n" +
                "shards_registered_users " + itoa(m.registered) + "\n" +
                "shards_attestations_accepted " + itoa(m.attOK) + "\n" +
                "shards_attestations_rejected " + itoa(m.attRej) + "\n" +
                "shards_spawns_created " + itoa(m.spawnsCreated) + "\n" +
                "shards_batches_sent " + itoa(m.batchesSent) + "\n" +
                "shards_batches_included " + itoa(m.batchesIncluded) + "\n"
}

func itoa(v int) string {
        if v == 0 {
                return "0"
        }
        neg := v < 0
        if neg {
                v = -v
        }
        var b [20]byte
        i := len(b)
        for v > 0 {
                i--
                b[i] = byte('0' + v%10)
                v /= 10
        }
        if neg {
                i--
                b[i] = byte('-')
        }
        return string(b[i:])
}

// Handler — роутер Go 1.22 (методы и пути в паттернах) + журнал запросов.
func (d *Deps) Handler() http.Handler {
        mux := http.NewServeMux()

        mux.HandleFunc("POST /api/v1/auth/register", d.authRegister)
        mux.HandleFunc("POST /api/v1/auth/refresh", d.authRefresh)

        mux.HandleFunc("GET /api/v1/me", d.authed(d.me))
        mux.HandleFunc("PATCH /api/v1/me/wallet", d.authed(d.meWallet))
        mux.HandleFunc("PATCH /api/v1/me/settings", d.authed(d.meSettings))
        mux.HandleFunc("GET /api/v1/me/attestations", d.authed(d.meAttestations))

        mux.HandleFunc("POST /api/v1/spawns/scan", d.authed(d.spawnScan))
        mux.HandleFunc("GET /api/v1/spawns/nearby", d.authed(d.spawnsNearby))
        mux.HandleFunc("GET /api/v1/spawns/{id}", d.authed(d.spawnGet))
        mux.HandleFunc("GET /api/v1/spawns/{id}/verify", d.authed(d.spawnVerify))

        mux.HandleFunc("POST /api/v1/attestations", d.authed(d.attest))
        mux.HandleFunc("GET /api/v1/attestations/{id}", d.authed(d.attGet))

        mux.HandleFunc("GET /api/v1/chain/batches", d.authed(d.chainBatches))
        mux.HandleFunc("GET /api/v1/season/goal", d.authed(d.seasonGoal))

        mux.HandleFunc("GET /ws", d.Hub.HandleWS)
        mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) {
                writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
        })
        mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
                w.Header().Set("Content-Type", "text/plain; version=0.0.4")
                _, _ = w.Write([]byte(d.Metrics.Snapshot()))
        })

        return requestLogger(mux)
}

// ── журнал HTTP-запросов (финальный список п.7) ──

// requestLogger — простое логирование в stdout (journalctl -u shards):
// метод, путь, статус, длительность, IP. Приватность:
//   • путь пишется БЕЗ query — там lat/lng, сырые координаты не логируются;
//   • тела запросов (device_id, аттестация, точки) не читаются и не пишутся;
//   • /health, /metrics и /ws не логируются (шум и hijack-соединения).
func requestLogger(next http.Handler) http.Handler {
        return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
                switch r.URL.Path {
                case "/health", "/metrics", "/ws":
                        next.ServeHTTP(w, r)
                        return
                }
                start := time.Now()
                rec := &statusRecorder{ResponseWriter: w}
                next.ServeHTTP(rec, r)
                status := rec.status
                if status == 0 {
                        status = http.StatusOK
                }
                log.Printf("[http] %s %s %d %s ip=%s",
                        r.Method, r.URL.Path, status,
                        time.Since(start).Round(time.Millisecond), clientIP(r))
        })
}

// statusRecorder — запоминает код ответа для журнала.
type statusRecorder struct {
        http.ResponseWriter
        status int
}

func (r *statusRecorder) WriteHeader(code int) {
        r.status = code
        r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
        if r.status == 0 {
                r.status = http.StatusOK
        }
        return r.ResponseWriter.Write(b)
}

// ── middleware ──

type authedFunc func(w http.ResponseWriter, r *http.Request, userID string)

func (d *Deps) authed(f authedFunc) http.HandlerFunc {
        return func(w http.ResponseWriter, r *http.Request) {
                tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
                userID, err := d.Auth.ParseAccess(tok)
                if err != nil {
                        writeErr(w, http.StatusUnauthorized, err)
                        return
                }
                f(w, r, userID)
        }
}

// NewIPTracker — трекер устройств по IP (ТЗ 3.5).
func NewIPTracker() *ipTracker {
        return &ipTracker{ips: map[string]map[string]time.Time{}}
}

// ipTracker — «много устройств с одного IP» (ТЗ 3.5): device_id за час.
type ipTracker struct {
        mu  sync.Mutex
        ips map[string]map[string]time.Time // ip → deviceID → seen
}

// Register — фиксация устройства на IP, возврат числа устройств за час.
func (t *ipTracker) Register(ip, deviceID string) int {
        t.mu.Lock()
        defer t.mu.Unlock()
        now := time.Now()
        if t.ips[ip] == nil {
                t.ips[ip] = map[string]time.Time{}
        }
        t.ips[ip][deviceID] = now
        n := 0
        for dev, seen := range t.ips[ip] {
                if now.Sub(seen) > time.Hour {
                        delete(t.ips[ip], dev)
                        continue
                }
                n++
        }
        return n
}

func clientIP(r *http.Request) string {
        // Прямой адрес; X-Forwarded-For берём только от шлюза (docker-compose).
        if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
                parts := strings.Split(xff, ",")
                return strings.TrimSpace(parts[0])
        }
        i := strings.LastIndex(r.RemoteAddr, ":")
        if i > 0 {
                return r.RemoteAddr[:i]
        }
        return r.RemoteAddr
}

// ── helpers ──

func writeJSON(w http.ResponseWriter, code int, v any) {
        w.Header().Set("Content-Type", "application/json")
        w.WriteHeader(code)
        _ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
        writeJSON(w, code, map[string]string{"error": err.Error()})
}

func decode(r *http.Request, v any) error {
        defer r.Body.Close()
        dec := json.NewDecoder(r.Body)
        if err := dec.Decode(v); err != nil {
                return errJSONBody
        }
        return nil
}

var errJSONBody = errStr("невалидный JSON тела")

type errStr string

func (e errStr) Error() string { return string(e) }
