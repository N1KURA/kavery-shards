package api

import (
        "bytes"
        "encoding/json"
        "fmt"
        "net/http"
        "net/http/httptest"
        "strings"
        "testing"
        "time"

        "shards/internal/attestation"
        "shards/internal/auth"
        "shards/internal/cache"
        "shards/internal/model"
        "shards/internal/spawn"
        "shards/internal/store/mem"
        "shards/internal/ws"
)

// newServer — полный контур MVP-1 на httptest (без Kavery: батчи off).
func newServer(t *testing.T) (*httptest.Server, *mem.Store) {
        t.Helper()
        st := mem.New()
        authSvc, err := auth.NewService(st, auth.BasicVerifier{}, strings.Repeat("jwt-secret-", 4))
        if err != nil {
                t.Fatal(err)
        }
        center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
        osm := &e2eOSM{center: center}
        spawner := spawn.NewService(st, cache.NewMem(), osm, st.Zones, NewUUID, 1_000_000, 3.0)
        attSvc := attestation.NewService(st, cache.NewMem(), attestation.DeviceVerifier(auth.BasicVerifier{}), nil, NewUUID)

        deps := &Deps{
                Auth:    authSvc,
                Spawner: spawner,
                Att:     attSvc,
                Hub:     ws.NewHub(authSvc.ParseAccess),
                Store:   st,
                Batches: func(limit int) (any, error) { return st.Batches(limit) },
                Metrics: &Metrics{},
                Tracker: NewIPTracker(),
        }
        srv := httptest.NewServer(deps.Handler())
        t.Cleanup(srv.Close)
        return srv, st
}

type e2eOSM struct{ center model.GeoPoint }

func (o *e2eOSM) PedestrianAt(p model.GeoPoint) (string, bool, bool) {
        lat, lng := o.center.Lat, o.center.Lng
        if p.Lat <= lat+0.005 && p.Lat >= lat-0.005 && p.Lng <= lng+0.005 && p.Lng >= lng-0.005 {
                return "e2e-park", true, true
        }
        return "", false, false
}
func (o *e2eOSM) ExcludedAt(model.GeoPoint) (bool, error)                        { return false, nil }
func (o *e2eOSM) FootwayNear(p model.GeoPoint, _ float64) (model.GeoPoint, bool) { return p, true }

func postJSON(t *testing.T, url, token string, body any) (*http.Response, map[string]any) {
        t.Helper()
        b, _ := json.Marshal(body)
        req, _ := http.NewRequest(http.MethodPost, url, bytes.NewReader(b))
        req.Header.Set("Content-Type", "application/json")
        if token != "" {
                req.Header.Set("Authorization", "Bearer "+token)
        }
        resp, err := http.DefaultClient.Do(req)
        if err != nil {
                t.Fatal(err)
        }
        defer resp.Body.Close()
        var out map[string]any
        _ = json.NewDecoder(resp.Body).Decode(&out)
        return resp, out
}

func getJSON(t *testing.T, url, token string) (*http.Response, map[string]any) {
        t.Helper()
        req, _ := http.NewRequest(http.MethodGet, url, nil)
        if token != "" {
                req.Header.Set("Authorization", "Bearer "+token)
        }
        resp, err := http.DefaultClient.Do(req)
        if err != nil {
                t.Fatal(err)
        }
        defer resp.Body.Close()
        var out map[string]any
        _ = json.NewDecoder(resp.Body).Decode(&out)
        return resp, out
}

func patchJSON(t *testing.T, url, token string, body any) (*http.Response, map[string]any) {
        t.Helper()
        b, _ := json.Marshal(body)
        req, _ := http.NewRequest(http.MethodPatch, url, bytes.NewReader(b))
        req.Header.Set("Content-Type", "application/json")
        if token != "" {
                req.Header.Set("Authorization", "Bearer "+token)
        }
        resp, err := http.DefaultClient.Do(req)
        if err != nil {
                t.Fatal(err)
        }
        defer resp.Body.Close()
        var out map[string]any
        _ = json.NewDecoder(resp.Body).Decode(&out)
        return resp, out
}

// traceTo — пешая трасса ~9 м за 5 с (~1.8 м/с, живой курс).
func traceTo(to model.GeoPoint) []model.SensorSample {
        var out []model.SensorSample
        start := model.GeoPoint{Lat: to.Lat - 0.00008, Lng: to.Lng}
        for i := 0; i < 6; i++ {
                k := float64(i) / 5
                out = append(out, model.SensorSample{
                        T: float64(i), Lat: start.Lat + (to.Lat-start.Lat)*k, Lng: start.Lng + (to.Lng-start.Lng)*k,
                        AccM: 9.8, GyroM: 0.02, MagM: 48.0, Heading: 5.0 + float64(i)*2.0,
                })
        }
        return out
}

func TestE2EPlayerJourney(t *testing.T) {
        srv, st := newServer(t)
        base := srv.URL
        deviceID := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"

        // Health.
        resp, out := getJSON(t, base+"/health", "")
        if resp.StatusCode != 200 || out["status"] != "ok" {
                t.Fatalf("health: %d %v", resp.StatusCode, out)
        }

        // Регистрация (ТЗ 3.3): device_id UUID v4 + device attestation.
        resp, out = postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
                "device_id": deviceID, "device_attestation": "play-integrity-token-mock-xxxx",
        })
        if resp.StatusCode != 200 {
                t.Fatalf("register: %d %v", resp.StatusCode, out)
        }
        tok, _ := out["access_token"].(string)
        if tok == "" {
                t.Fatal("нет access token")
        }
        uid := out["user"].(map[string]any)["id"].(string)
        // Повторная регистрация того же device_id — тот же игрок.
        _, out2 := postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
                "device_id": deviceID, "device_attestation": "play-integrity-token-mock-xxxx",
        })
        if out2["user"].(map[string]any)["id"].(string) != uid {
                t.Fatal("повторная регистрация создала второго игрока")
        }

        // Без токена — 401 (middleware).
        resp, _ = getJSON(t, base+"/api/v1/me", "")
        if resp.StatusCode != http.StatusUnauthorized {
                t.Fatalf("me без токена: %d", resp.StatusCode)
        }

        // Сканирование → спавн в кольце (ТЗ 1.1, 3.1).
        resp, out = postJSON(t, base+"/api/v1/spawns/scan", tok, map[string]any{
                "lat": 55.75, "lng": 37.61,
        })
        if resp.StatusCode != http.StatusCreated {
                t.Fatalf("scan: %d %v", resp.StatusCode, out)
        }
        // Тело ответа — сам осколок (id, point, ttl, seed_server_hash…).
        sp, _ := out["id"].(string)
        if sp == "" {
                t.Fatalf("spawn id пуст: %v", out)
        }
        // seed_server скрыт до подписания (ТЗ 3.1 п.7).
        if _, ok := out["seed_server"]; ok && out["seed_server"] != nil {
                if out["seed_server"].(string) != "" {
                        t.Fatal("seed_server раскрыт до подписания")
                }
        }

        // Аттестация (ТЗ 3.2): точка = точка осколка.
        spawnObj, _ := st.SpawnByID(sp)
        resp, out = postJSON(t, base+"/api/v1/attestations", tok, map[string]any{
                "spawn_id":           sp,
                "timestamp":          time.Now().UnixMilli(),
                "point":              spawnObj.Point,
                "device_attestation": "play-integrity-token-mock-xxxx",
                "sensor_trace":       traceTo(spawnObj.Point),
        })
        if resp.StatusCode != http.StatusCreated {
                t.Fatalf("attest: %d %v", resp.StatusCode, out)
        }
        balance, _ := out["balance"].(float64)
        if balance != 1_000_000 {
                t.Fatalf("баланс после аттестации: %v", balance)
        }

        // Профиль: баланс и настройки (ТЗ 3.4).
        _, out = getJSON(t, base+"/api/v1/me", tok)
        if out["balance"].(float64) != 1_000_000 {
                t.Fatalf("me.balance: %v", out["balance"])
        }
        // Настройки (PATCH, ТЗ 6): радиус вне 200–500 → 400.
        resp, _ = patchJSON(t, base+"/api/v1/me/settings", tok, map[string]any{"radar_radius_m": 100})
        if resp.StatusCode != http.StatusBadRequest {
                t.Fatalf("settings 100 м должен отклоняться: %d", resp.StatusCode)
        }
        _, out = patchJSON(t, base+"/api/v1/me/settings", tok, map[string]any{"radar_radius_m": 450})
        if out["settings"].(map[string]any)["radar_radius_m"].(float64) != 450 {
                t.Fatal("settings не применились")
        }

        // История аттестаций.
        _, out = getJSON(t, base+"/api/v1/me/attestations?limit=10", tok)
        atts := out["attestations"].([]any)
        if len(atts) != 1 {
                t.Fatalf("история: %d", len(atts))
        }

        // Соседние осколки / verify / batches (ТЗ раздел 6).
        _, out = getJSON(t, fmt.Sprintf("%s/api/v1/spawns/nearby?lat=55.75&lng=37.61&radius=600", base), tok)
        _ = out
        _, out = getJSON(t, base+"/api/v1/spawns/"+sp+"/verify", tok)
        if out["revealed"] != true { // осколок claimed → seed раскрыт
                t.Fatalf("verify: %v", out)
        }
        _, out = getJSON(t, base+"/api/v1/chain/batches?limit=20", tok)
        if _, ok := out["batches"]; !ok {
                t.Fatal("нет ключа batches")
        }

        // Метрики Prometheus.
        req, _ := http.NewRequest(http.MethodGet, base+"/metrics", nil)
        mr, err := http.DefaultClient.Do(req)
        if err != nil {
                t.Fatal(err)
        }
        mr.Body.Close()

        // WS: JWT в handshake (ТЗ 3.6).
        wsURL := "ws" + strings.TrimPrefix(base, "http") + "/ws?token=" + tok
        _ = wsURL // подключение проверяется в ws-тесте пакета ws
}
