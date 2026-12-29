// Live-интеграция Chain Client MVP-1 с реальным узлом Kavery 1.5.11.12.
// Запуск: KAVERY_LIVE_URL=http://127.0.0.1:17000 KAVERY_LIVE_KEY=<hex32> go test ./live/ -v
// Без переменных окружения тест пропускается (CI — мок-узел в batcher_test).
package live

import (
	"context"
	"encoding/hex"
	"os"
	"testing"
	"time"

	"shards/internal/attestation"
	"shards/internal/batcher"
	"shards/internal/cache"
	"shards/internal/chainclient"
	"shards/internal/challenge"
	"shards/internal/kaverytx"
	"shards/internal/model"
	"shards/internal/spawn"
	"shards/internal/store/mem"
	"shards/internal/testtee"
)

type liveOSM struct{ center model.GeoPoint }

func (o *liveOSM) PedestrianAt(model.GeoPoint) (string, bool, bool) { return "live-park", true, true }
func (o *liveOSM) ExcludedAt(model.GeoPoint) (bool, error)          { return false, nil }
func (o *liveOSM) FootwayNear(p model.GeoPoint, _ float64) (model.GeoPoint, bool) {
	return p, true
}

var seq = 0

func testUUID() string {
	seq++
	return "00000000-0000-4000-8000-0000000000" + string(rune('a'+seq%26))
}

func TestLiveBatchFixation(t *testing.T) {
	url := os.Getenv("KAVERY_LIVE_URL")
	keyHex := os.Getenv("KAVERY_LIVE_KEY")
	if url == "" || keyHex == "" {
		t.Skip("live-узел не задан (KAVERY_LIVE_URL/KAVERY_LIVE_KEY)")
	}
	seed, err := hexDecode32(keyHex)
	if err != nil {
		t.Fatal(err)
	}
	key, err := kaverytx.NewKeyFromSeed(seed)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("адрес сервера Shards: %s", key.Address())

	chain, err := chainclient.NewClient([]chainclient.NodeConfig{{Name: "n1", URL: url}}, key)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	stats := chain.RefreshStats(ctx)
	t.Logf("узел: height=%d tip=%s", stats["n1"].Height, stats["n1"].TipHash[:16])

	// Три аттестации в mem-хранилище (полный спавн → подача).
	st := mem.New()
	cc := cache.NewMem()
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	spawner := spawn.NewService(st, cc, &liveOSM{center: center}, st.Zones, testUUID, 1_000_000, 3.0)
	ca := testtee.NewCA()
	chSvc := challenge.NewService(challenge.NewMemStore(), testUUID)
	attSvc := attestation.NewService(st, cc, chSvc, ca.Config(true), nil, testUUID)
	if err := st.CreateUser(&model.User{ID: "player-live", DeviceID: "dev-live", Flags: []string{}}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		// Cooldown 120 с: спавны разнесены по времени (ТЗ античит п.4.3).
		now := time.Now().Add(time.Duration(i) * 121 * time.Second)
		sp, err := spawner.Create("player-live", center, now)
		if err != nil {
			t.Fatalf("спавн %d: %v", i, err)
		}
		_, ch, err := chSvc.IssueOut(challenge.KindAttestation, "player-live", sp.ID, "")
		if err != nil {
			t.Fatalf("challenge %d: %v", i, err)
		}
		chBytes, _ := hex.DecodeString(ch.ChallengeHex)
		chain := ca.Issue(testtee.Options{Challenge: chBytes})
		trace := testtee.Walk(sp.Point, 32, 1.5)
		traceHash := testtee.WalkTraceHash(trace)
		// Симуляция реальной ходьбы между осколками (анти-телепорт).
		cc.RememberLocation("player-live", model.GeoPoint{Lat: trace[0].Lat, Lng: trace[0].Lng}, 8, time.Now().Add(-10*time.Minute))
		proof := chain.Proof(ch.ChallengeID, ch.ChallengeHex, sp.ID+"|"+traceHash)
		last := trace[len(trace)-1]
		req := attestation.Request{
			SpawnID: sp.ID, Timestamp: sp.CreatedAt.Add(3 * time.Second).UnixMilli(),
			Point:       model.GeoPoint{Lat: last.Lat, Lng: last.Lng},
			ChallengeID: ch.ChallengeID, DeviceAtt: &proof,
			SensorTrace: trace, TraceHash: traceHash,
		}
		if _, err := attSvc.Submit("player-live", req, "ip"); err != nil {
			t.Fatalf("аттестация %d: %v", i, err)
		}
	}

	// ОДИН ТИК БАТЧЕРА: Меркл-корень → self-Transfer → POST /api/tx →
	// ожидание включения в блок через GET /api/tx/:id.
	b := batcher.New(st, chain, nil, time.Hour, 200)
	if err := b.Tick(ctx); err != nil {
		t.Fatalf("Tick: %v", err)
	}

	batches, _ := st.Batches(10)
	if len(batches) == 0 || batches[0].BlockHeight == 0 {
		t.Fatalf("батч не включён: %+v", batches)
	}
	bt := batches[0]
	t.Logf("БАТЧ #%d включён В БЛОК %d реального узла Kavery 1.5.11.12 (root=%s…)",
		bt.ID, bt.BlockHeight, bt.MerkleRoot[:12])
	t.Logf("TX_ID=%s", bt.TxID)

	// Независимая сверка через API узла: транзакция найдена в цепи.
	stt, err := chain.TxStatus(ctx, bt.TxID)
	if err != nil || !stt.Found || stt.InMempool {
		t.Fatalf("tx не найден в цепи: %v %+v", err, stt)
	}
	t.Logf("подтверждение узла: block=%d confirmations=%d", stt.BlockHeight, stt.Confirmations)
}

func hexDecode32(s string) ([]byte, error) {
	out := make([]byte, 32)
	if len(s) != 64 {
		return nil, os.ErrInvalid
	}
	for i := 0; i < 32; i++ {
		hi := hexVal(s[i*2])
		lo := hexVal(s[i*2+1])
		if hi < 0 || lo < 0 {
			return nil, os.ErrInvalid
		}
		out[i] = byte(hi<<4 | lo)
	}
	return out, nil
}

func hexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}
