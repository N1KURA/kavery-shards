package api

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"shards/internal/anticheat"
	"shards/internal/attestation"
	"shards/internal/auth"
	"shards/internal/cache"
	"shards/internal/challenge"
	"shards/internal/model"
	"shards/internal/spawn"
	"shards/internal/store/mem"
	"shards/internal/testtee"
	"shards/internal/ws"
)

// newServer — полный контур MVP-1 на httptest (без Kavery: батчи off,
// TEE — на тестовом корне testtee).
func newServer(t *testing.T) (*httptest.Server, *mem.Store, *cache.Mem, *testtee.CA) {
	t.Helper()
	st := mem.New()
	cc := cache.NewMem()
	authSvc, err := auth.NewService(st, auth.BasicVerifier{}, strings.Repeat("jwt-secret-", 4))
	if err != nil {
		t.Fatal(err)
	}
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	osm := &e2eOSM{center: center}
	spawner := spawn.NewService(st, cc, osm, st.Zones, NewUUID, 1_000_000, 3.0)
	ca := testtee.NewCA()
	chSvc := challenge.NewService(challenge.NewMemStore(), NewUUID)
	attSvc := attestation.NewService(st, cc, chSvc, ca.Config(true), nil, NewUUID)

	deps := &Deps{
		Auth:       authSvc,
		Spawner:    spawner,
		Att:        attSvc,
		Hub:        ws.NewHub(authSvc.ParseAccess),
		Store:      st,
		Cache:      cc,
		Challenges: chSvc,
		Tee:        ca.Config(true),
		Flagger:    anticheat.NewFlagger(nil),
		Batches:    func(limit int) (any, error) { return st.Batches(limit) },
		Metrics:    &Metrics{},
		Tracker:    NewIPTracker(),
	}
	srv := httptest.NewServer(deps.Handler())
	t.Cleanup(srv.Close)
	return srv, st, cc, ca
}

// session — зарегистрированный игрок с токеном (TEE-регистрация).
type session struct {
	token string
	uid   string
	devID string
}

// registerWithTEE — POST /device/challenge → POST /auth/register с цепочкой.
func registerWithTEE(t *testing.T, base string, ca *testtee.CA, deviceID string) session {
	t.Helper()
	_, out := postJSON(t, base+"/api/v1/device/challenge", "", map[string]any{"device_id": deviceID})
	chID, _ := out["challenge_id"].(string)
	chHex, _ := out["challenge_hex"].(string)
	if chID == "" || chHex == "" {
		t.Fatalf("device challenge: %v", out)
	}
	chBytes, _ := hex.DecodeString(chHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	resp, out2 := postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
		"device_id":          deviceID,
		"device_attestation": chain.Proof(chID, chHex, ""),
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("register: %d %v", resp.StatusCode, out2)
	}
	tok, _ := out2["access_token"].(string)
	uid, _ := out2["user"].(map[string]any)["id"].(string)
	if tok == "" || uid == "" {
		t.Fatalf("нет токена/игрока: %v", out2)
	}
	return session{token: tok, uid: uid, devID: deviceID}
}

// deviceProofChallenge — POST /device/challenge с JWT (kind=device_proof).
func deviceProofChallenge(t *testing.T, base, token string) (id, hexStr string) {
	t.Helper()
	_, out := postJSON(t, base+"/api/v1/device/challenge", token, map[string]any{
		"device_id": "", "kind": "device_proof",
	})
	id, _ = out["challenge_id"].(string)
	hexStr, _ = out["challenge_hex"].(string)
	if id == "" || hexStr == "" {
		t.Fatalf("device proof challenge: %v", out)
	}
	return id, hexStr
}

// scanWithProof — скан с device_proof: location + TEE-цепочка.
func scanWithProof(t *testing.T, base, token string, ca *testtee.CA, lat, lng float64) (*http.Response, map[string]any) {
	t.Helper()
	chID, chHex := deviceProofChallenge(t, base, token)
	chBytes, _ := hex.DecodeString(chHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	proof := chain.Proof(chID, chHex, "")
	return postJSON(t, base+"/api/v1/spawns/scan", token, map[string]any{
		"location":     map[string]any{"lat": lat, "lng": lng, "accuracy_m": 8, "timestamp_ms": time.Now().UnixMilli()},
		"device_proof": proof,
	})
}

// scanWithAcc — как scanWithProof, но с заданной точностью GPS (тесты шума
// фикса: полевой баг 29.12 — Wi-Fi/сотовый фикс «прыгает» при accuracy ≤30 м).
func scanWithAcc(t *testing.T, base, token string, ca *testtee.CA, lat, lng, accM float64) (*http.Response, map[string]any) {
	t.Helper()
	chID, chHex := deviceProofChallenge(t, base, token)
	chBytes, _ := hex.DecodeString(chHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	proof := chain.Proof(chID, chHex, "")
	return postJSON(t, base+"/api/v1/spawns/scan", token, map[string]any{
		"location":     map[string]any{"lat": lat, "lng": lng, "accuracy_m": accM, "timestamp_ms": time.Now().UnixMilli()},
		"device_proof": proof,
	})
}

// attestWithTEE — полный контур аттестации: challenge → трасса → подача.
func attestWithTEE(t *testing.T, base, token string, ca *testtee.CA, spID string, spawnPoint model.GeoPoint) (*http.Response, map[string]any) {
	t.Helper()
	_, out := postJSON(t, base+"/api/v1/attestations/challenge", token, map[string]any{"spawn_id": spID})
	chID, _ := out["challenge_id"].(string)
	chHex, _ := out["challenge_hex"].(string)
	if chID == "" {
		t.Fatalf("attestation challenge: %v", out)
	}
	chBytes, _ := hex.DecodeString(chHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	trace := testtee.Walk(spawnPoint, 32, 1.5)
	traceHash := testtee.WalkTraceHash(trace)
	proof := chain.Proof(chID, chHex, spID+"|"+traceHash)
	last := trace[len(trace)-1]
	return postJSON(t, base+"/api/v1/attestations", token, map[string]any{
		"spawn_id":           spID,
		"timestamp":          time.Now().UnixMilli(),
		"point":              map[string]any{"lat": last.Lat, "lng": last.Lng},
		"challenge_id":       chID,
		"device_attestation": proof,
		"sensor_trace":       trace,
		"trace_hash":         traceHash,
	})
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

func errCode(out map[string]any) string {
	c, _ := out["code"].(string)
	return c
}

func TestE2EPlayerJourney(t *testing.T) {
	srv, st, cc, ca := newServer(t)
	base := srv.URL
	deviceID := "3f2504e0-4f89-41d3-9a0c-0305e82c3301"

	// Health.
	resp, out := getJSON(t, base+"/health", "")
	if resp.StatusCode != 200 || out["status"] != "ok" {
		t.Fatalf("health: %d %v", resp.StatusCode, out)
	}

	// Регистрация БЕЗ TEE-аттестации → 403 device_attestation_required
	// (ТЗ п.2: fail-closed).
	resp, out = postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
		"device_id": deviceID,
	})
	if resp.StatusCode != http.StatusForbidden || errCode(out) != "device_attestation_required" {
		t.Fatalf("register без TEE должен быть 403: %d %v", resp.StatusCode, out)
	}

	// Регистрация с TEE-аттестацией (challenge + цепочка + подпись).
	s := registerWithTEE(t, base, ca, deviceID)
	uid := s.uid

	// Повторная регистрация того же device_id — тот же игрок.
	s2 := registerWithTEE(t, base, ca, deviceID)
	if s2.uid != uid {
		t.Fatal("повторная регистрация создала второго игрока")
	}

	// Без токена — 401 (middleware).
	resp, _ = getJSON(t, base+"/api/v1/me", "")
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("me без токена: %d", resp.StatusCode)
	}

	// Скан БЕЗ device_proof → 403 device_proof_required (ТЗ п.4).
	resp, out = postJSON(t, base+"/api/v1/spawns/scan", s.token, map[string]any{
		"lat": 55.75, "lng": 37.61,
	})
	if resp.StatusCode != http.StatusForbidden || errCode(out) != "device_proof_required" {
		t.Fatalf("scan без proof: %d %v", resp.StatusCode, out)
	}
	// Флаг за попытку скана без proof (ТЗ п.7).
	u, _ := st.UserByID(uid)
	if u.AttemptFlags != 1 {
		t.Fatalf("флаг за скан без proof: %d", u.AttemptFlags)
	}

	// Скан с TEE-proof → 201, персональный осколок (ТЗ п.4).
	resp, out = scanWithProof(t, base, s.token, ca, 55.75, 37.61)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scan: %d %v", resp.StatusCode, out)
	}
	spID, _ := out["id"].(string)
	if spID == "" {
		t.Fatalf("spawn id пуст: %v", out)
	}
	// Персональный: user_id = владельцу.
	spObj, _ := st.SpawnByID(spID)
	if spObj.UserID != uid {
		t.Fatalf("спавн не персональный: %q vs %q", spObj.UserID, uid)
	}
	// seed_server скрыт до подписания (ТЗ 3.1 п.7).
	if sv, ok := out["seed_server"]; ok && sv != nil && sv.(string) != "" {
		t.Fatal("seed_server раскрыт до подписания")
	}

	// Повторный скан при активном осколке → 409 spawn_already_active
	// с возвратом текущего (ТЗ п.4.3; та же точка — скорость 0, телепорта нет).
	resp, out = scanWithProof(t, base, s.token, ca, 55.75, 37.61)
	if resp.StatusCode != http.StatusConflict || errCode(out) != "spawn_already_active" {
		t.Fatalf("второй scan: %d %v", resp.StatusCode, out)
	}
	if cur, ok := out["spawn"].(map[string]any); !ok || cur["id"].(string) != spID {
		t.Fatalf("409 не вернул текущий осколок: %v", out)
	}

	// /spawns/nearby: только СВОИ осколки (ТЗ п.4.2). Второй игрок не
	// должен видеть осколок первого.
	sOther := registerWithTEE(t, base, ca, "3f2504e0-4f89-41d3-9a0c-0305e82c3303")
	_, outOther := getJSON(t, fmt.Sprintf("%s/api/v1/spawns/nearby?lat=%f&lng=%f&radius=2000", base, spObj.Point.Lat, spObj.Point.Lng), sOther.token)
	if list, ok := outOther["spawns"].([]any); ok {
		for _, it := range list {
			if it.(map[string]any)["id"].(string) == spID {
				t.Fatal("nearby отдал чужой осколок")
			}
		}
	}

	// Аттестация с 5 точками → 422 trace_too_short (ТЗ п.11.3).
	_, chOut := postJSON(t, base+"/api/v1/attestations/challenge", s.token, map[string]any{"spawn_id": spID})
	chID5, _ := chOut["challenge_id"].(string)
	chHex5, _ := chOut["challenge_hex"].(string)
	chBytes5, _ := hex.DecodeString(chHex5)
	chain5 := ca.Issue(testtee.Options{Challenge: chBytes5})
	trace5 := testtee.Walk(spObj.Point, 32, 1.5)[:5]
	hash5 := testtee.WalkTraceHash(trace5)
	proof5 := chain5.Proof(chID5, chHex5, spID+"|"+hash5)
	last5 := trace5[len(trace5)-1]
	resp, out = postJSON(t, base+"/api/v1/attestations", s.token, map[string]any{
		"spawn_id": spID, "timestamp": time.Now().UnixMilli(),
		"point":        map[string]any{"lat": last5.Lat, "lng": last5.Lng},
		"challenge_id": chID5, "device_attestation": proof5,
		"sensor_trace": trace5, "trace_hash": hash5,
	})
	if resp.StatusCode != 422 || errCode(out) != "trace_too_short" {
		t.Fatalf("5 точек: %d %v", resp.StatusCode, out)
	}

	// trace_incomplete=true → 422 проверяется в TestTraceIncompleteRejected
	// (пакет attestation): здесь 2 malicious-попытки до валидной подачи —
	// третья означила бы теневой бан до успешной аттестации.

	// Симуляция реальной ходьбы: последняя позиция (точка скана) 3 мин назад.
	cc.RememberLocation(uid, model.GeoPoint{Lat: 55.75, Lng: 37.61}, 8, time.Now().Add(-3*time.Minute))

	// Полная валидная аттестация → 201, баланс, verified (ТЗ п.5/п.6).
	resp, out = attestWithTEE(t, base, s.token, ca, spID, spObj.Point)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("attest: %d %v", resp.StatusCode, out)
	}
	balance, _ := out["balance"].(float64)
	if balance != 1_000_000 {
		t.Fatalf("баланс после аттестации: %v", balance)
	}
	att, _ := out["attestation"].(map[string]any)
	if att["verified"] != true || att["trace_hash"] == "" {
		t.Fatalf("verified/trace_hash: %v", att)
	}

	// Профиль: баланс и настройки (ТЗ 3.4).
	_, out = getJSON(t, base+"/api/v1/me", s.token)
	if out["balance"].(float64) != 1_000_000 {
		t.Fatalf("me.balance: %v", out["balance"])
	}
	// Настройки (PATCH, ТЗ 6): радиус вне 200–500 → 400.
	resp, _ = patchJSON(t, base+"/api/v1/me/settings", s.token, map[string]any{"radar_radius_m": 100})
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("settings 100 м должен отклоняться: %d", resp.StatusCode)
	}
	_, out = patchJSON(t, base+"/api/v1/me/settings", s.token, map[string]any{"radar_radius_m": 450})
	if out["settings"].(map[string]any)["radar_radius_m"].(float64) != 450 {
		t.Fatal("settings не применились")
	}

	// История аттестаций: 1 rejected (коротая трасса) + 1 pending.
	_, out = getJSON(t, base+"/api/v1/me/attestations?limit=10", s.token)
	atts := out["attestations"].([]any)
	if len(atts) != 2 {
		t.Fatalf("история: %d", len(atts))
	}

	// Соседние осколки / verify / batches (ТЗ раздел 6).
	_, out = getJSON(t, fmt.Sprintf("%s/api/v1/spawns/nearby?lat=55.75&lng=37.61&radius=600", base), s.token)
	_ = out
	_, out = getJSON(t, base+"/api/v1/spawns/"+spID+"/verify", s.token)
	if out["revealed"] != true { // осколок claimed → seed раскрыт
		t.Fatalf("verify: %v", out)
	}
	_, out = getJSON(t, base+"/api/v1/chain/batches?limit=20", s.token)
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
	wsURL := "ws" + strings.TrimPrefix(base, "http") + "/ws?token=" + s.token
	_ = wsURL // подключение проверяется в ws-тесте пакета ws
}

// Полевой случай 31.12 (12:24 MSK): журнал VPS показывал «POST /attestations
// 422 100ms» БЕЗ причины — код отказа видел только клиент. Хендлер обязан
// писать [attestation] reject со статусом, машиночитаемым кодом
// (trace_too_short/no_movement/too_far/…) и uid_hash (ТЗ п.7: user_id в
// общий журнал не пишется).
func TestAttestRejectLogging(t *testing.T) {
	srv, st, _, ca := newServer(t)
	base := srv.URL
	s := registerWithTEE(t, base, ca, "3f2504e0-4f89-41d3-9a0c-0305e82c3304")
	resp, out := scanWithProof(t, base, s.token, ca, 55.75, 37.61)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scan: %d %v", resp.StatusCode, out)
	}
	spID, _ := out["id"].(string)
	spObj, _ := st.SpawnByID(spID)

	// Захват журнала на время подачи (все [http]/[attestation]/[anticheat]
	// строки запроса попадают в буфер).
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)

	// 5 точек → 422 trace_too_short; причина обязана попасть в журнал.
	_, chOut := postJSON(t, base+"/api/v1/attestations/challenge", s.token, map[string]any{"spawn_id": spID})
	chID, _ := chOut["challenge_id"].(string)
	chHex, _ := chOut["challenge_hex"].(string)
	chBytes, _ := hex.DecodeString(chHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	trace := testtee.Walk(spObj.Point, 32, 1.5)[:5]
	hash := testtee.WalkTraceHash(trace)
	proof := chain.Proof(chID, chHex, spID+"|"+hash)
	last := trace[len(trace)-1]
	resp, out = postJSON(t, base+"/api/v1/attestations", s.token, map[string]any{
		"spawn_id": spID, "timestamp": time.Now().UnixMilli(),
		"point":        map[string]any{"lat": last.Lat, "lng": last.Lng},
		"challenge_id": chID, "device_attestation": proof,
		"sensor_trace": trace, "trace_hash": hash,
	})
	log.SetOutput(prev)
	if resp.StatusCode != 422 || errCode(out) != "trace_too_short" {
		t.Fatalf("5 точек: %d %v", resp.StatusCode, out)
	}
	for _, want := range []string{
		"[attestation] reject",
		"status=422",
		"code=trace_too_short",
		"uid_hash=" + anticheat.UIDHash(s.uid),
	} {
		if !strings.Contains(buf.String(), want) {
			t.Fatalf("в журнале нет %q:\n%s", want, buf.String())
		}
	}
}

// Финальный список п.7: журнал запросов содержит метод/путь/статус,
// но НЕ содержит координат (query срезается) и не пишется для /health.
func TestRequestLoggerPrivacy(t *testing.T) {
	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	h := requestLogger(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	}))

	// Координаты в query не должны попасть в журнал.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/spawns/nearby?lat=55.123456&lng=37.654321&radius=500", nil)
	req.RemoteAddr = "203.0.113.7:55555"
	h.ServeHTTP(httptest.NewRecorder(), req)

	out := buf.String()
	if strings.Contains(out, "55.123456") || strings.Contains(out, "37.654321") ||
		strings.Contains(out, "lat=") || strings.Contains(out, "lng=") {
		t.Fatalf("координаты в журнале: %q", out)
	}
	if !strings.Contains(out, "[http] GET /api/v1/spawns/nearby 200") {
		t.Fatalf("нет записи о запросе: %q", out)
	}

	// /health не логируется вообще.
	buf.Reset()
	req2 := httptest.NewRequest(http.MethodGet, "/health", nil)
	h.ServeHTTP(httptest.NewRecorder(), req2)
	if buf.String() != "" {
		t.Fatalf("/health не должен логироваться: %q", buf.String())
	}
}

// Кооп-цель сезона (GET /api/v1/season/goal): контракт ответа — ровно
// {"goal", "collected", "me"} (НЕ меняется по ТЗ «не трогать»).
func TestSeasonGoal(t *testing.T) {
	srv, st, cc, ca := newServer(t)
	base := srv.URL

	s := registerWithTEE(t, base, ca, "3f2504e0-4f89-41d3-9a0c-0305e82c3302")

	// До аттестаций: цель по умолчанию 1000 (SEASON_GOAL не задан), collected=0.
	resp, out := getJSON(t, base+"/api/v1/season/goal", s.token)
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
	if out["goal"].(float64) != 1000 {
		t.Fatalf("goal: %v", out["goal"])
	}
	if out["collected"].(float64) != 0 || out["me"].(float64) != 0 {
		t.Fatalf("до аттестаций: %v", out)
	}

	// Одна аттестация → collected=1, me=1.
	resp, out = scanWithProof(t, base, s.token, ca, 55.75, 37.61)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scan: %d %v", resp.StatusCode, out)
	}
	sp, _ := out["id"].(string)
	spawnObj, err := st.SpawnByID(sp)
	if err != nil {
		t.Fatal(err)
	}
	cc.RememberLocation(s.uid, model.GeoPoint{Lat: 55.75, Lng: 37.61}, 8, time.Now().Add(-3*time.Minute))
	resp, out = attestWithTEE(t, base, s.token, ca, sp, spawnObj.Point)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("attest: %d %v", resp.StatusCode, out)
	}
	resp, out = getJSON(t, base+"/api/v1/season/goal", s.token)
	if out["collected"].(float64) != 1 || out["me"].(float64) != 1 {
		t.Fatalf("после аттестации: %v", out)
	}
	if out["goal"].(float64) != 1000 {
		t.Fatalf("goal после аттестации: %v", out["goal"])
	}
}

// ТЗ п.4.3: скан чаще 1 раза в 15 с → 429; после claimed — cooldown 120 с.
func TestScanRateLimitAndCooldown(t *testing.T) {
	srv, st, cc, ca := newServer(t)
	base := srv.URL
	s := registerWithTEE(t, base, ca, "3f2504e0-4f89-41d3-9a0c-0305e82c3304")

	// Скан с точностью >30 м → 422 gps_inaccurate.
	chID, chHex := deviceProofChallenge(t, base, s.token)
	chBytes, _ := hex.DecodeString(chHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	resp, out := postJSON(t, base+"/api/v1/spawns/scan", s.token, map[string]any{
		"location":     map[string]any{"lat": 55.75, "lng": 37.61, "accuracy_m": 55, "timestamp_ms": time.Now().UnixMilli()},
		"device_proof": chain.Proof(chID, chHex, ""),
	})
	if resp.StatusCode != 422 || errCode(out) != "gps_inaccurate" {
		t.Fatalf("accuracy 55: %d %v", resp.StatusCode, out)
	}

	// Валидный скан.
	resp, out = scanWithProof(t, base, s.token, ca, 55.75, 37.61)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("scan: %d %v", resp.StatusCode, out)
	}
	spID := out["id"].(string)

	// Осколок claimed: активного спавна больше нет — телепорт-проверка
	// достижима (проверка 409 теперь стоит ДО анти-телепорта).
	spObj, _ := st.SpawnByID(spID)
	spObj.Status = model.SpawnStatusClaimed
	_ = st.UpdateSpawn(spObj)

	// Мгновенный телепорт: скан за 7500 км через 2 с → 422 teleport + флаг
	// (прыжок в другой регион, >5 км — однозначный телепорт).
	cc.RememberLocation(s.uid, model.GeoPoint{Lat: 55.75, Lng: 37.61}, 8, time.Now().Add(-2*time.Second))
	resp, out = scanWithProof(t, base, s.token, ca, 40.71, -74.01) // Нью-Йорк
	if resp.StatusCode != 422 || errCode(out) != "teleport" {
		t.Fatalf("телепорт-скан: %d %v", resp.StatusCode, out)
	}
	u, _ := st.UserByID(s.uid)
	foundTele := false
	for _, f := range u.Flags {
		if f == "teleport" {
			foundTele = true
		}
	}
	if !foundTele {
		t.Fatalf("флаг teleport: %v", u.Flags)
	}

	// Осколок claimed → cooldown: новый скан в течение 120 с → 429.
	resp, out = scanWithProof(t, base, s.token, ca, 55.75, 37.61)
	if resp.StatusCode != http.StatusTooManyRequests || errCode(out) != "spawn_cooldown" {
		t.Fatalf("cooldown: %d %v", resp.StatusCode, out)
	}
}

// Полевой баг 29.12 (родственник impossible_speed 16b8e2f / no_movement
// 97f0436): прыжок Wi-Fi/сотового фикса на ~1.4 км при заявленной точности
// 25 м давал честному игроку 422 teleport + флаг за каждый «Повторить» →
// 3 флага → теневой бан. Теперь: прыжок в пределах суммарной точности —
// шум GPS, скан проходит; >30 м/с, но ≤5 км — 422 БЕЗ флага; только
// однозначный прыжок в другой регион ставит флаг.
func TestScanTeleportNoise(t *testing.T) {
	srv, st, cc, ca := newServer(t)
	base := srv.URL
	s := registerWithTEE(t, base, ca, "3f2504e0-4f89-41d3-9a0c-0305e82c3306")

	// 1) Прыжок фикса ~1.4 км за 5 с (≈275 м/с): три «Повторить» подряд —
	//    все 422 teleport и НИ ОДНОГО флага (раньше это был теневой бан).
	cc.RememberLocation(s.uid, model.GeoPoint{Lat: 55.7510, Lng: 37.6200}, 25, time.Now().Add(-5*time.Second))
	for i := 0; i < 3; i++ {
		resp, out := scanWithAcc(t, base, s.token, ca, 55.7400, 37.6100, 25)
		if resp.StatusCode != 422 || errCode(out) != "teleport" {
			t.Fatalf("прыжок ~1.4 км #%d: %d %v", i, resp.StatusCode, out)
		}
	}
	u, _ := st.UserByID(s.uid)
	if len(u.Flags) != 0 || u.ShadowBan {
		t.Fatalf("шум GPS не должен флагать: flags=%v shadow_ban=%v", u.Flags, u.ShadowBan)
	}

	// 2) Прыжок 50 м при dt=1 с (>30 м/с), но в пределах суммарной точности
	//    (25+25+30=80 м) — это шум GPS: скан проходит, осколок создаётся.
	cc.RememberLocation(s.uid, model.GeoPoint{Lat: 55.75, Lng: 37.61}, 25, time.Now().Add(-1*time.Second))
	resp, out := scanWithAcc(t, base, s.token, ca, 55.7504, 37.6104, 25)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("скан в пределах шума GPS: %d %v", resp.StatusCode, out)
	}
	spID := out["id"].(string)

	// 3) Однозначный телепорт (Москва → Нью-Йорк, ~7500 км): 422 + ФЛАГ
	//    (контракт e2e шага 7 сохранён). Активный осколок закрываем claimed,
	//    иначе 409 spawn_already_active сработал бы до телепорта.
	spObj, _ := st.SpawnByID(spID)
	spObj.Status = model.SpawnStatusClaimed
	_ = st.UpdateSpawn(spObj)
	cc.RememberLocation(s.uid, model.GeoPoint{Lat: 55.75, Lng: 37.61}, 8, time.Now().Add(-2*time.Second))
	resp, out = scanWithProof(t, base, s.token, ca, 40.71, -74.01)
	if resp.StatusCode != 422 || errCode(out) != "teleport" {
		t.Fatalf("телепорт-скан: %d %v", resp.StatusCode, out)
	}
	u, _ = st.UserByID(s.uid)
	foundTele := false
	for _, f := range u.Flags {
		if f == "teleport" {
			foundTele = true
		}
	}
	if !foundTele {
		t.Fatalf("флаг teleport при прыжке в другой регион: %v", u.Flags)
	}
	if u.ShadowBan {
		t.Fatal("один флаг не должен банить")
	}
}

// ТЗ п.7/п.11.12: 3 флага → теневой бан → scan/attestation 403 shadowbanned.
func TestShadowBanGate(t *testing.T) {
	srv, st, _, ca := newServer(t)
	base := srv.URL
	s := registerWithTEE(t, base, ca, "3f2504e0-4f89-41d3-9a0c-0305e82c3305")

	// 3 флага напрямую через стор (как их ставит Flagger).
	u, _ := st.UserByID(s.uid)
	f := anticheat.NewFlagger(nil)
	f.AddFlag(u, "trace_incomplete_not_allowed")
	f.AddFlag(u, "mock_location")
	f.AddFlag(u, "teleport")
	_ = st.UpdateUser(u)

	resp, out := scanWithProof(t, base, s.token, ca, 55.75, 37.61)
	if resp.StatusCode != http.StatusForbidden || errCode(out) != "shadowbanned" {
		t.Fatalf("scan shadowbanned: %d %v", resp.StatusCode, out)
	}
	// Аттестационный challenge тоже закрыт.
	resp, out = postJSON(t, base+"/api/v1/attestations/challenge", s.token, map[string]any{"spawn_id": "x"})
	if resp.StatusCode != http.StatusForbidden || errCode(out) != "shadowbanned" {
		t.Fatalf("challenge shadowbanned: %d %v", resp.StatusCode, out)
	}
	// Профиль остаётся видимым (ТЗ п.7: «пользователь видит профиль»).
	resp, _ = getJSON(t, base+"/api/v1/me", s.token)
	if resp.StatusCode != 200 {
		t.Fatalf("me у забаненного: %d", resp.StatusCode)
	}
}

// ТЗ п.2: APK_CERT_SHA256 не задан — fail-closed (регистрация отклоняется).
func TestFailClosedWithoutAPKCert(t *testing.T) {
	st := mem.New()
	cc := cache.NewMem()
	authSvc, _ := auth.NewService(st, auth.BasicVerifier{}, strings.Repeat("jwt-secret-", 4))
	chSvc := challenge.NewService(challenge.NewMemStore(), NewUUID)
	ca := testtee.NewCA()
	cfg := ca.Config(true)
	cfg.APKCertSHA256 = "" // не задан оператором
	attSvc := attestation.NewService(st, cc, chSvc, cfg, nil, NewUUID)
	deps := &Deps{
		Auth: authSvc, Att: attSvc, Hub: ws.NewHub(authSvc.ParseAccess),
		Store: st, Cache: cc, Challenges: chSvc, Tee: cfg,
		Flagger: anticheat.NewFlagger(nil),
		Batches: func(limit int) (any, error) { return st.Batches(limit) },
		Metrics: &Metrics{}, Tracker: NewIPTracker(),
	}
	srv := httptest.NewServer(deps.Handler())
	defer srv.Close()
	base := srv.URL

	_, out := postJSON(t, base+"/api/v1/device/challenge", "", map[string]any{"device_id": "3f2504e0-4f89-41d3-9a0c-0305e82c3306"})
	chID, _ := out["challenge_id"].(string)
	chHex, _ := out["challenge_hex"].(string)
	chBytes, _ := hex.DecodeString(chHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	resp, out := postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
		"device_id":          "3f2504e0-4f89-41d3-9a0c-0305e82c3306",
		"device_attestation": chain.Proof(chID, chHex, ""),
	})
	if resp.StatusCode != http.StatusForbidden || errCode(out) != "apk_cert_mismatch" {
		t.Fatalf("без APK_CERT_SHA256: %d %v", resp.StatusCode, out)
	}
}
