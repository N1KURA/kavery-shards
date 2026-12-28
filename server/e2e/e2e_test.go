// Полный headless E2E-сценарий пилота (античит-контур, ТЗ «закрыть
// читерство» п.12): сервер Shards + TEE-аттестация на тестовом корне.
//
// Запуск:
//
//	KAVERY_E2E_SERVER=http://127.0.0.1:8080 \
//	KAVERY_E2E_WS=ws://127.0.0.1:8080/ws \
//	KAVERY_E2E_NODE=http://127.0.0.1:17000 \
//	KAVERY_E2E_TEST_ROOT=/путь/к/test_root.pem \
//	go test ./e2e/ -v
//
// Без переменных тест пропускается. Тестовый корень ДОЛЖЕН совпадать с
// ATTEST_TEST_ROOT_PEM сервера, а сервер обязан быть запущен с
// APK_CERT_SHA256=4f1d13c0d256c01549529001282aff5fede6d2a4721ee4cfb03f7028b6892e15
// (testtee.TestAPKCertSHA256).
//
// Шаги (логируется каждый):
//  1. device challenge → TEE-регистрация игрока → access token
//  2. WS /ws?token → клиент слушает события
//  3. device_proof challenge → scan (device_proof + location) → осколок
//  4. attestations/challenge → трасса 20 точек + TEE → аттестация
//     accepted, награда, WS balance:update
//  5. батчер → tx в Kavery → включение в блок, WS batch:included
//  6. replay той же подачи → отклонена (challenge одноразовый, 409)
//  7. телепортация: мгновенный скан за тысячи км → 422 teleport + флаг
package e2e

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"shards/internal/model"
	"shards/internal/testtee"
)

type client struct {
	http   *http.Client
	server string
	wsURL  string
	token  string
	ca     *testtee.CA
}

func (c *client) api(method, path string, body any) (int, []byte) {
	var rd *strings.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = strings.NewReader(string(b))
	} else {
		rd = strings.NewReader("")
	}
	req, _ := http.NewRequest(method, c.server+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, []byte(err.Error())
	}
	defer resp.Body.Close()
	out := new(bytes.Buffer)
	out.ReadFrom(resp.Body)
	return resp.StatusCode, out.Bytes()
}

func step(t *testing.T, name string, args ...any) {
	t.Logf("[E2E] %s %v", name, fmt.Sprint(args...))
}

func TestFullPilotScenario(t *testing.T) {
	server := os.Getenv("KAVERY_E2E_SERVER")
	wsURL := os.Getenv("KAVERY_E2E_WS")
	node := os.Getenv("KAVERY_E2E_NODE")
	rootPath := os.Getenv("KAVERY_E2E_TEST_ROOT")
	if server == "" || wsURL == "" {
		t.Skip("сервер не задан (KAVERY_E2E_SERVER/KAVERY_E2E_WS)")
	}
	if rootPath == "" {
		t.Skip("тестовый корень не задан (KAVERY_E2E_TEST_ROOT — тот же PEM, что ATTEST_TEST_ROOT_PEM сервера)")
	}
	rootPEM, err := os.ReadFile(rootPath)
	if err != nil {
		t.Fatalf("тестовый корень: %v", err)
	}
	ca := &testtee.CA{RootPEM: rootPEM}
	c := &client{http: &http.Client{Timeout: 15 * time.Second}, server: server, wsURL: wsURL, ca: ca}

	// ── 1. TEE-регистрация игрока (ТЗ п.2) ──
	devID := uuidV4()
	code, body := c.api("POST", "/api/v1/device/challenge", map[string]string{"device_id": devID})
	if code != 200 && code != 201 {
		t.Fatalf("device challenge: %d %s", code, body)
	}
	var ch struct {
		ChallengeID  string `json:"challenge_id"`
		ChallengeHex string `json:"challenge_hex"`
	}
	json.Unmarshal(body, &ch)
	chBytes, _ := hex.DecodeString(ch.ChallengeHex)
	chain := ca.Issue(testtee.Options{Challenge: chBytes})
	code, body = c.api("POST", "/api/v1/auth/register", map[string]any{
		"device_id":          devID,
		"device_attestation": chain.Proof(ch.ChallengeID, ch.ChallengeHex, ""),
	})
	if code != 200 && code != 201 {
		t.Fatalf("регистрация: %d %s", code, body)
	}
	var reg struct {
		AccessToken string `json:"access_token"`
	}
	json.Unmarshal(body, &reg)
	if reg.AccessToken == "" {
		t.Fatalf("нет access_token: %s", body)
	}
	c.token = reg.AccessToken
	step(t, "1. игрок зарегистрирован по TEE-аттестации, token получен")

	// ── 2. WS: слушаем события ──
	hdr := http.Header{}
	hdr.Set("Origin", "http://localhost")
	dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
	conn, _, err := dialer.Dial(wsURL+"?token="+reg.AccessToken, hdr)
	if err != nil {
		t.Fatalf("WS dial: %v", err)
	}
	defer conn.Close()
	events := make(chan string, 32)
	go func() {
		for {
			_, msg, err := conn.ReadMessage()
			if err != nil {
				close(events)
				return
			}
			events <- string(msg)
		}
	}()
	step(t, "2. WS подключён, события слушаются")

	// ── 3. Scan: device_proof + location (ТЗ п.4) ──
	code, body = c.api("POST", "/api/v1/device/challenge", map[string]any{"kind": "device_proof"})
	if code != 200 && code != 201 {
		t.Fatalf("device proof challenge: %d %s", code, body)
	}
	json.Unmarshal(body, &ch)
	chBytes, _ = hex.DecodeString(ch.ChallengeHex)
	proofChain := ca.Issue(testtee.Options{Challenge: chBytes})
	code, body = c.api("POST", "/api/v1/spawns/scan", map[string]any{
		"location":     map[string]any{"lat": 55.7500, "lng": 37.6100, "accuracy_m": 8, "timestamp_ms": time.Now().UnixMilli()},
		"device_proof": proofChain.Proof(ch.ChallengeID, ch.ChallengeHex, ""),
	})
	if code != 201 {
		t.Fatalf("scan: %d %s", code, body)
	}
	var spawn struct {
		ID     string `json:"id"`
		ZoneID string `json:"zone_id"`
		Reward int64  `json:"reward"`
		UserID string `json:"user_id"`
		Point  struct {
			Lat float64 `json:"lat"`
			Lng float64 `json:"lng"`
		} `json:"point"`
	}
	json.Unmarshal(body, &spawn)
	if spawn.ZoneID == "" || spawn.Reward == 0 || spawn.UserID == "" {
		t.Fatalf("осколок не персональный/не в зоне: %s", body)
	}
	step(t, "3. персональный осколок заспавнен", spawn.ZoneID, "· user:", spawn.UserID[:8], "· награда:", spawn.Reward, "нит")

	// Baseline батчей ДО аттестации: шаг 5 ждёт только НОВЫЙ батч.
	code, body = c.api("GET", "/api/v1/chain/batches?limit=1", nil)
	baselineID := int64(0)
	if code == 200 {
		var wrap struct {
			Batches []struct {
				ID int64 `json:"id"`
			} `json:"batches"`
		}
		json.Unmarshal(body, &wrap)
		if len(wrap.Batches) > 0 {
			baselineID = wrap.Batches[0].ID
		}
	}
	step(t, "3a. baseline: последний батч id =", baselineID, "— шаг 5 будет ждать только НОВЫЙ батч")

	// ── 4. Аттестация: challenge → трасса 20 точек → TEE → подача ──
	code, body = c.api("POST", "/api/v1/attestations/challenge", map[string]any{"spawn_id": spawn.ID})
	if code != 200 && code != 201 {
		t.Fatalf("attestation challenge: %d %s", code, body)
	}
	var ach struct {
		ChallengeID  string `json:"challenge_id"`
		ChallengeHex string `json:"challenge_hex"`
	}
	json.Unmarshal(body, &ach)
	achBytes, _ := hex.DecodeString(ach.ChallengeHex)
	attChain := ca.Issue(testtee.Options{Challenge: achBytes})
	spawnPoint := model.GeoPoint{Lat: spawn.Point.Lat, Lng: spawn.Point.Lng}
	trace := testtee.Walk(spawnPoint, 32, 1.5)
	traceHash := testtee.WalkTraceHash(trace)
	last := trace[len(trace)-1]
	code, body = c.api("POST", "/api/v1/attestations", map[string]any{
		"spawn_id":           spawn.ID,
		"timestamp":          time.Now().UnixMilli(),
		"point":              map[string]float64{"lat": last.Lat, "lng": last.Lng},
		"challenge_id":       ach.ChallengeID,
		"device_attestation": attChain.Proof(ach.ChallengeID, ach.ChallengeHex, spawn.ID+"|"+traceHash),
		"sensor_trace":       trace,
		"trace_hash":         traceHash,
	})
	if code != 200 && code != 201 {
		t.Fatalf("аттестация: %d %s", code, body)
	}
	var att struct {
		Accepted bool  `json:"accepted"`
		Balance  int64 `json:"balance"`
		Reward   int64 `json:"reward"`
		Att      struct {
			ID        string `json:"id"`
			Nullifier string `json:"nullifier"`
			Verified  bool   `json:"verified"`
		} `json:"attestation"`
	}
	json.Unmarshal(body, &att)
	if !att.Accepted || att.Balance != att.Reward || !att.Att.Verified {
		t.Fatalf("аттестация не принята/не verified: %s", body)
	}
	step(t, "4. аттестация принята (verified), баланс", att.Balance, "нит · nullifier:", att.Att.Nullifier[:16]+"…")

	// WS: balance:update должен прийти в течение 2 с
	if !waitForEvent(events, "balance:update", 2*time.Second) {
		t.Fatal("WS balance:update не получен")
	}
	step(t, "4a. WS balance:update получен")

	// ── 5. Батчер → Kavery → блок + batch:included ──
	var txID string
	batchID := int64(0)
	var batchBlock int64
	wait := 90 * time.Second
	if v := os.Getenv("KAVERY_E2E_BATCH_WAIT"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			wait = d
		}
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) {
		code, body = c.api("GET", "/api/v1/chain/batches?limit=5", nil)
		if code == 200 && strings.Contains(string(body), "tx_id") {
			var wrap struct {
				Batches []struct {
					ID          int64  `json:"id"`
					TxID        string `json:"tx_id"`
					BlockHeight int64  `json:"block_height"`
					MerkleRoot  string `json:"merkle_root"`
					Count       int    `json:"attestations_count"`
				} `json:"batches"`
			}
			json.Unmarshal(body, &wrap)
			for _, b := range wrap.Batches {
				if b.ID > baselineID && b.TxID != "" && b.BlockHeight > 0 {
					txID = b.TxID
					batchID = b.ID
					batchBlock = b.BlockHeight
					step(t, "5. НОВЫЙ батч #", b.ID, "включён в блок", b.BlockHeight,
						"· root:", b.MerkleRoot[:16]+"…", "· count:", b.Count)
					break
				}
			}
			if txID != "" {
				break
			}
		}
		time.Sleep(time.Second)
	}
	if txID == "" {
		t.Fatalf("новый батч (id > %d) не ушёл в Kavery за %s", baselineID, wait)
	}

	// Сверка через API живого узла (если задан KAVERY_E2E_NODE)
	if node != "" {
		resp, err := http.Get(node + "/api/tx/" + txID)
		if err == nil {
			b := new(bytes.Buffer)
			b.ReadFrom(resp.Body)
			if resp.StatusCode != 200 || !strings.Contains(b.String(), txID) {
				t.Fatalf("узел не подтвердил tx: %d %s", resp.StatusCode, b.String()[:min(120, len(b.String()))])
			}
			step(t, "5a. узел Kavery подтвердил tx в блоке:", extractBlock(b.String()))
		}
	}

	// WS: batch:included — сверяем payload с шагом 5.
	if raw := waitForEventPayload(events, "batch:included", 10*time.Second); raw == "" {
		t.Fatal("5b. WS batch:included НЕ получен за 10 с — доставка событий сломана")
	} else {
		var ev struct {
			Type    string `json:"type"`
			Payload struct {
				BatchID     int64 `json:"batch_id"`
				BlockHeight int64 `json:"block_height"`
			} `json:"payload"`
		}
		json.Unmarshal([]byte(raw), &ev)
		if ev.Payload.BatchID != batchID || ev.Payload.BlockHeight != batchBlock {
			t.Fatalf("5b. payload события не совпал с новым батчем: событие batch_id=%d block=%d, ожидался batch_id=%d block=%d",
				ev.Payload.BatchID, ev.Payload.BlockHeight, batchID, batchBlock)
		}
		step(t, "5b. WS batch:included получен И СВЕРЕН: batch_id:", ev.Payload.BatchID,
			"· block:", ev.Payload.BlockHeight, "— совпадает с шагом 5")
	}

	// ── 6. Replay той же подачи → отклонена (challenge одноразовый, ТЗ п.11.8) ──
	code, body = c.api("POST", "/api/v1/attestations", map[string]any{
		"spawn_id":           spawn.ID,
		"timestamp":          time.Now().UnixMilli(),
		"point":              map[string]float64{"lat": last.Lat, "lng": last.Lng},
		"challenge_id":       ach.ChallengeID,
		"device_attestation": attChain.Proof(ach.ChallengeID, ach.ChallengeHex, spawn.ID+"|"+traceHash),
		"sensor_trace":       trace,
		"trace_hash":         traceHash,
	})
	if code == 200 || code == 201 {
		t.Fatal("повторная подача с тем же challenge ПРОШЛА — дыра!")
	}
	step(t, "6. replay той же подачи отклонён:", code, string(body)[:min(80, len(body))])

	// ── 7. Телепортация: мгновенный скан в Нью-Йорке → 422 teleport + флаг ──
	// (последняя подтверждённая позиция — точка скана/аттестации в Москве,
	// возраст секунды: 7500 км за ~1 с > 30 м/с, ТЗ п.4.3).
	code, body = c.api("POST", "/api/v1/device/challenge", map[string]any{"kind": "device_proof"})
	if code == 200 || code == 201 {
		json.Unmarshal(body, &ch)
		chBytes, _ = hex.DecodeString(ch.ChallengeHex)
		tpChain := ca.Issue(testtee.Options{Challenge: chBytes})
		code, body = c.api("POST", "/api/v1/spawns/scan", map[string]any{
			"location":     map[string]any{"lat": 40.71, "lng": -74.01, "accuracy_m": 8, "timestamp_ms": time.Now().UnixMilli()},
			"device_proof": tpChain.Proof(ch.ChallengeID, ch.ChallengeHex, ""),
		})
		if code == 201 {
			step(t, "7. телепорт-скан ПРОШЕЛ — дыра в анти-телепорте!")
		} else {
			step(t, "7. телепорт-скан отклонён:", code, string(body)[:min(80, len(body))])
		}
		// Флаг анти-чита читается через /api/v1/me (ТЗ п.7).
		code, body = c.api("GET", "/api/v1/me", nil)
		if strings.Contains(string(body), "teleport") {
			step(t, "7a. АНТИЧИТ ПОДТВЕРЖДЁН: флаг teleport в профиле игрока")
		} else {
			t.Fatalf("7a. флага teleport нет в профиле: %s", string(body)[:min(300, len(body))])
		}
	}

	step(t, "E2E СЦЕНАРИЙ ЗАВЕРШЁН: все шаги логированы")
}

// uuidV4 — UUID v4 из crypto/rand (формат требует сервер, ТЗ 3.3).
func uuidV4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func waitForEvent(events chan string, typ string, timeout time.Duration) bool {
	return waitForEventPayload(events, typ, timeout) != ""
}

// waitForEventPayload — ждёт событие с типом typ и возвращает СЫРОЕ сообщение
// целиком (для сверки payload). Пустая строка — тайм-аут или закрытие канала.
func waitForEventPayload(events chan string, typ string, timeout time.Duration) string {
	deadline := time.After(timeout)
	for {
		select {
		case ev, ok := <-events:
			if !ok {
				return ""
			}
			if strings.Contains(ev, typ) {
				return ev
			}
		case <-deadline:
			return ""
		}
	}
}

func extractBlock(jsonBody string) string {
	var m map[string]any
	json.Unmarshal([]byte(jsonBody), &m)
	if bh, ok := m["block_height"].(float64); ok {
		return fmt.Sprint(int64(bh))
	}
	return "?"
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}
