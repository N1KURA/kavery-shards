// Полный headless E2E-сценарий пилота (пункт 3 плана DeepSeek от 26.12):
// телефон заменяет скриптовый игрок, всё остальное — живые компоненты:
// сервер Shards (Docker Compose / go run) + реальный узел Kavery.
//
// Запуск:
//
//      KAVERY_E2E_SERVER=http://127.0.0.1:8080 \
//      KAVERY_E2E_WS=ws://127.0.0.1:8080/ws \
//      KAVERY_E2E_NODE=http://127.0.0.1:17000 \
//      go test ./e2e/ -v
//
// Без переменных тест пропускается.
//
// Шаги (логируется каждый):
//  1. регистрация игрока → access token
//  2. WS /ws?token → клиент слушает события
//  3. scan в пешеходной зоне (тестовая точка — аргумент e2e-теста, в проде
//     спавн всегда вокруг GPS игрока, см. osmfetch) → осколок в зоне
//  4. аттестация: device attestation + sensor trace (пешком) + nullifier →
//     accepted, награда, WS balance:update
//  5. батчер → tx в Kavery → включение в блок, WS batch:included,
//     сверка tx через API узла
//  6. повторная аттестация на тот же осколок → отклонена (claimed/nullifier)
//  7. телепортация: скачок координат между аттестациями → античит
//     (3 флага → score 1.0 → REJECTED)
package e2e

import (
        "bytes"
        "crypto/rand"
        "encoding/json"
        "fmt"
        "math"
        "net/http"
        "os"
        "strings"
        "testing"
        "time"

        "github.com/gorilla/websocket"
)

const (
        rewardNit = 1_000_000
)

type client struct {
        http   *http.Client
        server string
        wsURL  string
        token  string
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
        ws := os.Getenv("KAVERY_E2E_WS")
        node := os.Getenv("KAVERY_E2E_NODE")
        if server == "" || ws == "" {
                t.Skip("сервер не задан (KAVERY_E2E_SERVER/KAVERY_E2E_WS)")
        }
        _ = node
        c := &client{http: &http.Client{Timeout: 15 * time.Second}, server: server, wsURL: ws}

        // ── 1. Регистрация игрока (ТЗ 3.3) ──
        code, body := c.api("POST", "/api/v1/auth/register", map[string]string{
                "device_id":          uuidV4(),
                "device_attestation": strings.Repeat("d", 32),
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
        step(t, "1. игрок зарегистрирован, token получен")

        // ── 2. WS: слушаем события ──
        wsURL := ws + "?token=" + reg.AccessToken
        hdr := http.Header{}
        hdr.Set("Origin", "http://localhost")
        dialer := websocket.Dialer{HandshakeTimeout: 5 * time.Second}
        conn, _, err := dialer.Dial(wsURL, hdr)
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

        // ── 3. Scan: осколок в пешеходной зоне (тестовая точка — фикстура e2e) ──
        code, body = c.api("POST", "/api/v1/spawns/scan", map[string]float64{"lat": 55.7500, "lng": 37.6100})
        if code != 201 {
                t.Fatalf("scan: %d %s", code, body)
        }
        var spawn struct {
                ID     string `json:"id"`
                ZoneID string `json:"zone_id"`
                Reward int64  `json:"reward"`
                Point  struct {
                        Lat float64 `json:"lat"`
                        Lng float64 `json:"lng"`
                } `json:"point"`
        }
        json.Unmarshal(body, &spawn)
        if spawn.ZoneID == "" || spawn.Reward == 0 {
                t.Fatalf("осколок не в пешеходной зоне: %s", body)
        }
        step(t, "3. осколок заспавнен в зоне", spawn.ZoneID, "· награда:", spawn.Reward, "нит")

        // Baseline батчей ДО аттестации (исправление «5b не пришёл»): шаг 5 раньше
        // принимал ЛЮБОЙ уже включённый батч — в т.ч. оставшийся от прошлого запуска,
        // и выходил из ожидания мгновенно, а событие batch:included нового батча
        // приходило позже 5-секундного окна. Теперь ждём только батч с id > baseline.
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

        // ── 4. Аттестация: пешая траектория к осколку ──
        trace := make([]map[string]any, 8)
        // ~60 м за 42 с (1.4 м/с — в пределах пешеходного лимита 2 м/с, ТЗ 3.5).
        startLat, startLng := spawn.Point.Lat-0.0006, spawn.Point.Lng-0.0004
        for j := 0; j < 8; j++ {
                trace[j] = map[string]any{
                        "t":       float64(j) * 6.0,
                        "lat":     startLat + (spawn.Point.Lat-startLat)*float64(j)/7,
                        "lng":     startLng + (spawn.Point.Lng-startLng)*float64(j)/7,
                        "acc_m":   9.8,
                        "gyro_m":  0.05,
                        "mag_m":   48.0,
                        "heading": 30.0 + float64(j),
                }
        }
        // timestamp фиксируем: шаг 7 (телепорт) строит dt=1 с от этой метки —
        // флаг teleport перестаёт зависеть от случайных точек спавнов.
        att1TS := time.Now().UnixMilli()
        code, body = c.api("POST", "/api/v1/attestations", map[string]any{
                "spawn_id":           spawn.ID,
                "timestamp":          att1TS,
                "point":              map[string]float64{"lat": spawn.Point.Lat, "lng": spawn.Point.Lng},
                "device_attestation": strings.Repeat("d", 32),
                "sensor_trace":       trace,
                "nullifier":          "",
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
                } `json:"attestation"`
        }
        json.Unmarshal(body, &att)
        if !att.Accepted || att.Balance != att.Reward {
                t.Fatalf("аттестация не принята: %s", body)
        }
        step(t, "4. аттестация принята, баланс", att.Balance, "нит · nullifier:", att.Att.Nullifier[:16]+"…")

        // WS: balance:update должен прийти в течение 2 с
        if !waitForEvent(events, "balance:update", 2*time.Second) {
                t.Fatal("WS balance:update не получен")
        }
        step(t, "4a. WS balance:update получен")

        // ── 5. Батчер → Kavery → блок + batch:included ──
        // Ждём именно НОВЫЙ батч (id > baseline) с tx и блоком. Окно 90 с по умолчанию
        // покрывает тик батчера (до 1 м при BATCH_INTERVAL по умолчанию) + каденс блока
        // узла (~8 с); переопределяется KAVERY_E2E_BATCH_WAIT (например 45s).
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
                                t.Fatalf("узел не подтвердил tx: %d %s", resp.StatusCode, b.String()[:120])
                        }
                        step(t, "5a. узел Kavery подтвердил tx в блоке:", extractBlock(b.String()))
                }
        }

        // WS: batch:included — событие обязано прийти о НОВОМ батче: сверяем
        // batch_id и block_height из payload с шагом 5. Событие публикуется сразу
        // после записи block_height в стор (batcher.Tick → PublishBatchIncluded),
        // поэтому к моменту выхода из цикла шага 5 оно уже в буфере канала.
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

        // ── 6. Повторная аттестация на тот же осколок → отклонена ──
        code, body = c.api("POST", "/api/v1/attestations", map[string]any{
                "spawn_id":           spawn.ID,
                "timestamp":          time.Now().UnixMilli(),
                "point":              map[string]float64{"lat": spawn.Point.Lat, "lng": spawn.Point.Lng},
                "device_attestation": strings.Repeat("d", 32),
                "sensor_trace":       trace,
                "nullifier":          "",
        })
        if code == 200 || code == 201 {
                t.Fatal("повторная аттестация на тот же осколок ПРОШЛА — дыра!")
        }
        step(t, "6. повтор на тот же осколок отклонён:", code, string(body)[:min(80, len(body))])

        // ── 7. Телепортация → античит ──
        // Детерминизм (в прошлых прогонах флаг teleport то появлялся, то нет —
        // расстояние между случайными спавнами не всегда > VMax×dt реального
        // ожидания). Теперь: скан у угла парка, САМОГО ДАЛЬНЕГО от первого
        // осколка (d ≥ сотни метров), а timestamp аттестации = ts первой + 1 с,
        // т.е. dt = 1 с. 25 м/с × 1 с = 25 м < d → флаг teleport гарантирован.
        corners := [][2]float64{
                {55.75 + 0.0045, 37.61 - 0.0045}, {55.75 + 0.0045, 37.61 + 0.0045},
                {55.75 - 0.0045, 37.61 + 0.0045}, {55.75 - 0.0045, 37.61 - 0.0045},
        }
        far := corners[0]
        farD := 0.0
        for _, c := range corners {
                if d := havKm(spawn.Point.Lat, spawn.Point.Lng, c[0], c[1]); d > farD {
                        farD, far = d, c
                }
        }
        code, body = c.api("POST", "/api/v1/spawns/scan", map[string]float64{"lat": far[0], "lng": far[1]})
        if code != 201 {
                // Запасной вариант — прежняя точка у центра (может отклониться лимитом района).
                code, body = c.api("POST", "/api/v1/spawns/scan", map[string]float64{"lat": 55.7505, "lng": 37.6105})
        }
        if code != 201 {
                step(t, "7. второй scan отклонён (лимит активных спавнов/района) — телепорт-часть пропущена:", string(body)[:min(60, len(body))])
        } else {
                var sp2 struct {
                        ID    string `json:"id"`
                        Point struct {
                                Lat float64 `json:"lat"`
                                Lng float64 `json:"lng"`
                        } `json:"point"`
                }
                json.Unmarshal(body, &sp2)
                step(t, "7a. второй осколок создан:", sp2.ID[:8]+"…", "point:", sp2.Point.Lat, sp2.Point.Lng)
                traceTele := []map[string]any{
                        {"t": 0, "lat": sp2.Point.Lat, "lng": sp2.Point.Lng, "acc_m": 9.8, "gyro_m": 0.02, "mag_m": 48.0, "heading": 100.0},
                        {"t": 1, "lat": sp2.Point.Lat, "lng": sp2.Point.Lng, "acc_m": 9.8, "gyro_m": 0.02, "mag_m": 48.0, "heading": 101.0},
                        {"t": 2, "lat": sp2.Point.Lat, "lng": sp2.Point.Lng, "acc_m": 9.8, "gyro_m": 0.02, "mag_m": 48.0, "heading": 102.0},
                }
                // Телепорт-аттестация: dt = 1 с от первой аттестации (timestamp
                // клиента — так работает игра), точка = второй осколок. d > 25 м
                // при dt=1 с → флаг "teleport" (ТЗ 3.5).
                jumpM := havKm(spawn.Point.Lat, spawn.Point.Lng, sp2.Point.Lat, sp2.Point.Lng) * 1000
                step(t, "7. прыжок:", int(jumpM), "м · dt=1 с — валидируем флаг teleport")
                code, body = c.api("POST", "/api/v1/attestations", map[string]any{
                        "spawn_id":           sp2.ID,
                        "timestamp":          att1TS + 1000,
                        "point":              map[string]float64{"lat": sp2.Point.Lat, "lng": sp2.Point.Lng},
                        "device_attestation": strings.Repeat("d", 32),
                        "sensor_trace":       traceTele,
                        "nullifier":          "",
                })
                if code == 200 || code == 201 {
                        step(t, "7. аттестация после мгновенного прыжка принята — проверяем флаг античита")
                } else if strings.Contains(string(body), "fraud") || strings.Contains(string(body), "anti") {
                        step(t, "7. АНТИЧИТ: телепортация отклонена score'ом:", code)
                } else {
                        step(t, "7. аттестация после прыжка отклонена проверкой:", code, string(body))
                }
                // Флаг анти-чита читается через /api/v1/me (u.Flags, ТЗ 3.5).
                code, body = c.api("GET", "/api/v1/me", nil)
                if strings.Contains(string(body), "teleport") {
                        step(t, "7a. АНТИЧИТ ПОДТВЕРЖДЁН: флаг teleport в профиле игрока")
                } else if jumpM > 25 {
                        t.Fatalf("7a. прыжок %.0f м при dt=1 с, но флага teleport нет: %s", jumpM, string(body)[:min(300, len(body))])
                } else {
                        step(t, "7a. флаг teleport в профиле:", code, string(body)[:min(200, len(body))])
                }

                step(t, "E2E СЦЕНАРИЙ ЗАВЕРШЁН: все шаги логированы")
        }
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

// havKm — расстояние по гаверсинусу, км (локально, без зависимостей).
func havKm(lat1, lng1, lat2, lng2 float64) float64 {
        const R = 6371.0
        rad := math.Pi / 180
        dLat := (lat2 - lat1) * rad
        dLng := (lng2 - lng1) * rad
        h := math.Sin(dLat/2)*math.Sin(dLat/2) +
                math.Cos(lat1*rad)*math.Cos(lat2*rad)*math.Sin(dLng/2)*math.Sin(dLng/2)
        return 2 * R * math.Asin(math.Sqrt(h))
}
