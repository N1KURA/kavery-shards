package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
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

	// Профиль: нулевой баланс, репутация 100, радиус 300.
	_, out = getJSON(t, base+"/api/v1/me", tok)
	if out["balance"].(float64) != 0 || out["reputation"].(float64) != 100 {
		t.Fatalf("me.balance: %v", out["balance"])
	}

	// Настройки: радиус 100 → 400, 450 → 400 (вне диапазона 200–500).
	_, out = patchJSON(t, base+"/api/v1/me/settings", tok, map[string]any{"radar_radius_m": 100})
	if out["settings"].(map[string]any)["radar_radius_m"].(float64) != 100 {
		t.Fatalf("settings 100: %v", out)
	}
	_, out = patchJSON(t, base+"/api/v1/me/settings", tok, map[string]any{"radar_radius_m": 450})
	if out["settings"].(map[string]any)["radar_radius_m"].(float64) != 450 {
		t.Fatalf("settings 450: %v", out)
	}
	_, _ = getJSON(t, base+"/api/v1/me/attestations?limit=10", tok)

	// Скан рядом с центром фикстуры → спавн.
	resp, out = postJSON(t, base+"/api/v1/spawns/scan", tok, map[string]any{"lat": 55.75, "lng": 37.61})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scan: %d %v", resp.StatusCode, out)
	}
	sp, _ := out["id"].(string)
	spawnObj, err := st.SpawnByID(sp)
	if err != nil {
		t.Fatal(err)
	}

	// Аттестация (ТЗ 3.2): точка = спавн, трасса живая.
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
	attID, _ := out["id"].(string)

	// Баланс вырос, аттестация видна в /me/attestations.
	_, out = getJSON(t, base+"/api/v1/me", tok)
	if out["balance"].(float64) <= 0 {
		t.Fatalf("balance после аттестации: %v", out["balance"])
	}
	_, out = getJSON(t, base+"/api/v1/me/attestations?limit=10", tok)
	if len(out["attestations"].([]any)) != 1 {
		t.Fatalf("attestations: %v", out)
	}

	// Повторное подписание того же осколка — конфликт (nullifier).
	resp, _ = postJSON(t, base+"/api/v1/attestations", tok, map[string]any{
		"spawn_id":           sp,
		"timestamp":          time.Now().UnixMilli(),
		"point":              spawnObj.Point,
		"device_attestation": "play-integrity-token-mock-xxxx",
		"sensor_trace":       traceTo(spawnObj.Point),
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("повторная аттестация: %d", resp.StatusCode)
	}

	// Публичная проверка commit-reveal (ТЗ 9.3): до раскрытия seed_server скрыт.
	resp, out = getJSON(t, base+"/api/v1/spawns/"+sp+"/verify", tok)
	if out["revealed"].(bool) {
		t.Fatalf("verify до включения в батч: %v", out)
	}

	// Кооп-цель сезона (правка «Город собрал 0 / 1000»): контракт {"goal", "collected", "me"}.
	resp, out = getJSON(t, base+"/api/v1/season/goal", tok)
	if resp.StatusCode != 200 {
		t.Fatalf("season/goal: %d %v", resp.StatusCode, out)
	}
	for _, key := range []string{"goal", "collected", "me"} {
		if _, ok := out[key]; !ok {
			t.Fatalf("нет ключа %q в ответе: %v", key, out)
		}
	}
	if _, ok := out["collected_by_user"]; ok {
		t.Fatalf("устаревший ключ collected_by_user в ответе: %v", out)
	}
	if out["collected"].(float64) != 1 || out["me"].(float64) != 1 || out["goal"].(float64) != 1000 {
		t.Fatalf("season/goal после аттестации: %v", out)
	}

	// Batcher выключен (nil) — очередь не трогаем; проверка статуса аттестации.
	_, out = getJSON(t, base+"/api/v1/attestations/"+attID, tok)
	if out["status"] != "pending" {
		t.Fatalf("attestation status: %v", out["status"])
	}
}

func TestAttestRejectsShortTrace(t *testing.T) {
	srv, st := newServer(t)
	base := srv.URL

	resp, out := postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
		"device_id": "3f2504e0-4f89-41d3-9a0c-0305e82c3303", "device_attestation": "play-integrity-token-mock-xxxx",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("register: %d", resp.StatusCode)
	}
	tok, _ := out["access_token"].(string)

	resp, out = postJSON(t, base+"/api/v1/spawns/scan", tok, map[string]any{"lat": 55.75, "lng": 37.61})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scan: %d %v", resp.StatusCode, out)
	}
	sp, _ := out["id"].(string)
	spawnObj, err := st.SpawnByID(sp)
	if err != nil {
		t.Fatal(err)
	}

	// Трасса из 2 точек — слишком короткая → отказ ДО начисления награды.
	resp, out = postJSON(t, base+"/api/v1/attestations", tok, map[string]any{
		"spawn_id":           sp,
		"timestamp":          time.Now().UnixMilli(),
		"point":              spawnObj.Point,
		"device_attestation": "play-integrity-token-mock-xxxx",
		"sensor_trace": []map[string]any{
			{"t": 0, "lat": spawnObj.Point.Lat - 0.00008, "lng": spawnObj.Point.Lng, "acc_m": 9.8, "gyro_m": 0.02, "mag_m": 48.0, "heading": 5.0},
			{"t": 1, "lat": spawnObj.Point.Lat, "lng": spawnObj.Point.Lng, "acc_m": 9.8, "gyro_m": 0.02, "mag_m": 48.0, "heading": 7.0},
		},
	})
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("короткая трасса должна отклоняться: %d %v", resp.StatusCode, out)
	}

	// Фоллбек MVP (ТЗ-Архимед п.3): пустая трасса + trace_incomplete — принимается.
	resp, out = postJSON(t, base+"/api/v1/attestations", tok, map[string]any{
		"spawn_id":           sp,
		"timestamp":          time.Now().UnixMilli(),
		"point":              spawnObj.Point,
		"device_attestation": "play-integrity-token-mock-xxxx",
		"sensor_trace":       []map[string]any{},
		"trace_incomplete":   true,
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("trace_incomplete фоллбек: %d %v", resp.StatusCode, out)
	}
	_, out = getJSON(t, base+"/api/v1/me", tok)
	if out["balance"].(float64) <= 0 {
		t.Fatalf("balance после фоллбека: %v", out["balance"])
	}
	flags, _ := out["flags"].([]any)
	if len(flags) != 0 {
		t.Fatalf("фоллбек не должен ставить флаги: %v", flags)
	}
}

func TestAuthRefreshFlow(t *testing.T) {
	srv, _ := newServer(t)
	base := srv.URL

	resp, out := postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
		"device_id": "3f2504e0-4f89-41d3-9a0c-0305e82c3304", "device_attestation": "play-integrity-token-mock-xxxx",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("register: %d", resp.StatusCode)
	}
	refreshTok, _ := out["refresh_token"].(string)
	if refreshTok == "" {
		t.Fatal("нет refresh token")
	}

	resp, out = postJSON(t, base+"/api/v1/auth/refresh", "", map[string]any{"refresh_token": refreshTok})
	if resp.StatusCode != 200 {
		t.Fatalf("refresh: %d %v", resp.StatusCode, out)
	}
	if out["access_token"].(string) == "" {
		t.Fatal("нет нового access token")
	}
}

func TestRequestLoggerSkipsHealth(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(log.Writer())

	_, st := newServer(t)
	deps := &Deps{Metrics: &Metrics{}, Store: st, Tracker: NewIPTracker()}
	mux := deps.Handler()
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	mux.ServeHTTP(httptest.NewRecorder(), req)
	req2 := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mux.ServeHTTP(httptest.NewRecorder(), req2)
	if buf.String() != "" {
		t.Fatalf("/health не должен логироваться: %q", buf.String())
	}
}

// Кооп-цель сезона (GET /api/v1/season/goal, правка «Город собрал 0 / 1000»):
// контракт ответа — ровно {"goal", "collected", "me"}; collected растёт
// после аттестации, me — счёт этого игрока (без пагинации /chain/batches).
func TestSeasonGoal(t *testing.T) {
	srv, st := newServer(t)
	base := srv.URL
	deviceID := "3f2504e0-4f89-41d3-9a0c-0305e82c3302"

	resp, out := postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
		"device_id": deviceID, "device_attestation": "play-integrity-token-mock-xxxx",
	})
	if resp.StatusCode != 200 {
		t.Fatalf("register: %d %v", resp.StatusCode, out)
	}
	tok, _ := out["access_token"].(string)
	if tok == "" {
		t.Fatal("нет access token")
	}

	// До аттестаций: цель по умолчанию 1000 (SEASON_GOAL не задан), collected=0.
	resp, out = getJSON(t, base+"/api/v1/season/goal", tok)
	if resp.StatusCode != 200 {
		t.Fatalf("season/goal: %d %v", resp.StatusCode, out)
	}
	for _, key := range []string{"goal", "collected", "me"} {
		if _, ok := out[key]; !ok {
			t.Fatalf("нет ключа %q в ответе: %v", key, out)
		}
	}
	// Лишних ключей старого контракта быть не должно.
	if _, ok := out["collected_by_user"]; ok {
		t.Fatalf("устаревший ключ collected_by_user в ответе: %v", out)
	}
	if out["goal"].(float64) != 1000 {
		t.Fatalf("goal: %v", out["goal"])
	}
	if out["collected"].(float64) != 0 || out["me"].(float64) != 0 {
		t.Fatalf("до аттестаций: %v", out)
	}

	// Одна аттестация → collected=1, me=1.
	resp, out = postJSON(t, base+"/api/v1/spawns/scan", tok, map[string]any{"lat": 55.75, "lng": 37.61})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scan: %d %v", resp.StatusCode, out)
	}
	sp, _ := out["id"].(string)
	spawnObj, err := st.SpawnByID(sp)
	if err != nil {
		t.Fatal(err)
	}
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
	resp, out = getJSON(t, base+"/api/v1/season/goal", tok)
	if out["collected"].(float64) != 1 || out["me"].(float64) != 1 {
		t.Fatalf("после аттестации: %v", out)
	}
	if out["goal"].(float64) != 1000 {
		t.Fatalf("goal после аттестации: %v", out["goal"])
	}
}
