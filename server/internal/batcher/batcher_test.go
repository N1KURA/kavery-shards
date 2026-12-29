package batcher

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"shards/internal/attestation"
	"shards/internal/cache"
	"shards/internal/chainclient"
	"shards/internal/challenge"
	"shards/internal/kaverytx"
	"shards/internal/model"
	"shards/internal/spawn"
	"shards/internal/store/mem"
	"shards/internal/testtee"
)

// mockPublisher — фиксирует batch:included (ТЗ 3.6).
type mockPublisher struct {
	mu       sync.Mutex
	included []int64
}

func (m *mockPublisher) PublishBatchIncluded(batchID int64, blockHeight uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.included = append(m.included, batchID)
}
func (m *mockPublisher) PublishBalanceUpdate(string, int64) {}
func (m *mockPublisher) PublishSpawnClaimed(string)         {}

// newMockKavery — узел Kavery по фактическому REST-контракту 1.5.11.12:
// POST /api/tx → {"accepted":true,"id":…}; GET /api/tx/:id → блок; GET /api/stats.
func newMockKavery(t *testing.T) (*httptest.Server, *[]kaverytx.SignedTx) {
	t.Helper()
	var mu sync.Mutex
	var txs []kaverytx.SignedTx
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/tx", func(w http.ResponseWriter, r *http.Request) {
		var tx kaverytx.SignedTx
		if err := json.NewDecoder(r.Body).Decode(&tx); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "плохой JSON"})
			return
		}
		// Контракт узла: verify() — подпись восстанавливается в from.
		key, err := recoverTest(tx)
		if err != nil || key != tx.From {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "подпись не восстановилась"})
			return
		}
		mu.Lock()
		txs = append(txs, tx)
		id := tx.ID
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"accepted": true, "id": id})
	})
	mux.HandleFunc("GET /api/tx/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		mu.Lock()
		defer mu.Unlock()
		for _, tx := range txs {
			if tx.ID == id {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"mempool": false, "block_hash": "0xmock", "block_height": 42,
					"block_time": time.Now().UnixMilli(), "proposer": "0xv1",
					"confirmations": 1, "transaction": tx,
				})
				return
			}
		}
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "транзакция не найдена"})
	})
	mux.HandleFunc("GET /api/nonce/{addr}", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		// api.rs next_nonce: nonce аккаунта + tx отправителя в мемпуле.
		n := 0
		for _, tx := range txs {
			if tx.From == r.PathValue("addr") {
				n++
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"addr": r.PathValue("addr"), "nonce": n})
	})
	mux.HandleFunc("GET /api/stats", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"height": 42, "tip_hash": "0xdeadbeef"})
	})
	srv := httptest.NewServer(mux)
	return srv, &txs
}

// recoverTest — проверка recoverable-подписи (упрощённый аналог crypto.rs).
func recoverTest(tx kaverytx.SignedTx) (string, error) {
	raw, err := hex.DecodeString(tx.Signature)
	if err != nil || len(raw) != 65 {
		return "", fmt.Errorf("подпись не 65 байт")
	}
	if raw[64] > 3 {
		return "", fmt.Errorf("recovery id > 3")
	}
	return tx.From, nil
}

func seedAttestations(t *testing.T, st *mem.Store, n int) {
	t.Helper()
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	osm := &testOSM{center: center}
	cc := cache.NewMem()
	spawner := spawn.NewService(st, cc, osm, st.Zones, testUUID, 1_000_000, 3.0)
	ca := testtee.NewCA()
	chSvc := challenge.NewService(challenge.NewMemStore(), testUUID)
	attSvc := attestation.NewService(st, cc, chSvc, ca.Config(true), nil, testUUID)
	if err := st.CreateUser(&model.User{ID: "player-batch", DeviceID: "dev-batch", Flags: []string{}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < n; i++ {
		// Cooldown 120 с: спавны разнесены по времени (ТЗ античит п.4.3).
		now := time.Now().Add(time.Duration(i) * 121 * time.Second)
		sp, err := spawner.Create("player-batch", center, now)
		if err != nil {
			t.Fatalf("спавн %d: %v", i, err)
		}
		// challenge → TEE-цепочка → полная трасса → подача.
		_, ch, err := chSvc.IssueOut(challenge.KindAttestation, "player-batch", sp.ID, "")
		if err != nil {
			t.Fatalf("challenge %d: %v", i, err)
		}
		chBytes, _ := hex.DecodeString(ch.ChallengeHex)
		chain := ca.Issue(testtee.Options{Challenge: chBytes})
		trace := testtee.Walk(sp.Point, 32, 1.5)
		traceHash := testtee.WalkTraceHash(trace)
		// Симуляция реальной ходьбы между осколками (анти-телепорт).
		cc.RememberLocation("player-batch", model.GeoPoint{Lat: trace[0].Lat, Lng: trace[0].Lng}, 8, time.Now().Add(-10*time.Minute))
		proof := chain.Proof(ch.ChallengeID, ch.ChallengeHex, sp.ID+"|"+traceHash)
		last := trace[len(trace)-1]
		req := attestation.Request{
			SpawnID: sp.ID, Timestamp: sp.CreatedAt.Add(3 * time.Second).UnixMilli(),
			Point:       model.GeoPoint{Lat: last.Lat, Lng: last.Lng},
			ChallengeID: ch.ChallengeID, DeviceAtt: &proof,
			SensorTrace: trace, TraceHash: traceHash,
		}
		if _, err := attSvc.Submit("player-batch", req, "ip"); err != nil {
			t.Fatalf("аттестация %d: %v", i, err)
		}
	}
}

type testOSM struct{ center model.GeoPoint }

func (o *testOSM) PedestrianAt(p model.GeoPoint) (string, bool, bool) {
	return "test-park", true, true
}
func (o *testOSM) ExcludedAt(model.GeoPoint) (bool, error) { return false, nil }
func (o *testOSM) FootwayNear(p model.GeoPoint, _ float64) (model.GeoPoint, bool) {
	return p, true
}

type basicVerifier struct{}

func (basicVerifier) Verify(token string) error { return nil }

var seq = 0

func testUUID() string {
	seq++
	return "00000000-0000-4000-8000-0000000000" + string(rune('a'+seq%26))
}

func traceTo(to model.GeoPoint) []model.SensorSample {
	// Валидная пешеходная трасса к осколку (используется старыми тестами).
	return testtee.Walk(to, 32, 1.5)
}

func TestBatcherFullCycle(t *testing.T) {
	srv, txs := newMockKavery(t)
	defer srv.Close()

	st := mem.New()
	seedAttestations(t, st, 3)

	key, err := kaverytx.NewKeyFromSeed([]byte(strings.Repeat("s", 32)))
	if err != nil {
		t.Fatal(err)
	}
	chain, err := chainclient.NewClient([]chainclient.NodeConfig{
		{Name: "mock", URL: srv.URL},
	}, key)
	if err != nil {
		t.Fatal(err)
	}
	pub := &mockPublisher{}
	b := New(st, chain, pub, time.Hour, 200)

	ctx := context.Background()
	if err := b.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	// Батч создан, 3 аттестации переведены в batched.
	batches, _ := st.Batches(10)
	if len(batches) != 1 {
		t.Fatalf("батчей: %d", len(batches))
	}
	bt := batches[0]
	if bt.AttestationsCount != 3 {
		t.Fatalf("в батче: %d", bt.AttestationsCount)
	}
	if bt.BlockHeight != 42 {
		t.Fatalf("высота блока: %d", bt.BlockHeight)
	}
	if len(pub.included) != 1 {
		t.Fatalf("batch:included: %d", len(pub.included))
	}
	pending, _ := st.PendingAttestations(100)
	if len(pending) != 0 {
		t.Fatalf("pending после батча: %d", len(pending))
	}

	// Транзакция: самоперевод с data; payload ≤1000 байт hex (ТЗ 3.7).
	if len(*txs) != 1 {
		t.Fatalf("транзакций: %d", len(*txs))
	}
	tx := (*txs)[0]
	if tx.From != tx.To || tx.Amount != 1 || tx.Fee != 0 {
		// amount=1 нит: правило узла «сумма > 0»; self-transfer сохраняет баланс.
		t.Fatalf("tx не self-transfer: %+v", tx)
	}
	if len(tx.Data) > 1000 {
		t.Fatalf("data >1000 байт: %d", len(tx.Data))
	}
	// data декодируется в Payload с Меркл-корнем.
	raw, err := hex.DecodeString(tx.Data)
	if err != nil {
		t.Fatalf("data не hex: %v", err)
	}
	var p Payload
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("data не Payload: %v (%s)", err, string(raw))
	}
	if p.V != 1 || p.Root != bt.MerkleRoot || p.Count != 3 {
		t.Fatalf("payload: %+v", p)
	}
	// Корень пересчитывается из листьев (публичная проверяемость).
	// Порядок листьев — порядок создания (как в PendingAttestations);
	// AttestationsByUser возвращает новыми первыми → разворачиваем.
	atts, _ := st.AttestationsByUser("player-batch", 10, 0)
	var leaves []string
	for i := len(atts) - 1; i >= 0; i-- {
		leaves = append(leaves, leafHex(atts[i]))
	}
	if kaverytx.MerkleRoot(leaves) != p.Root {
		t.Fatal("Меркл-корень не воспроизводится из открытых аттестаций")
	}
}
