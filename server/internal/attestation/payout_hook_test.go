// Тест хука выплат: принятая аттестация создаёт payout (с адресом → queued,
// без адреса → pending_address) на сумму начисленной награды.
package attestation

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"shards/internal/cache"
	"shards/internal/chainclient"
	"shards/internal/kaverytx"
	"shards/internal/model"
	"shards/internal/payout"
	"shards/internal/spawn"
	"shards/internal/store/mem"
)

var payoutPlayerAddr = "0x" + strings.Repeat("ab", 20)

func TestSubmitCreatesPayout(t *testing.T) {
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	st := mem.New()
	osm := &testOSM{center: center}
	spawner := spawn.NewService(st, cache.NewMem(), osm, st.Zones, testUUID, 1_000_000, 3.0)

	// Выплатный сервис на том же хранилище (узел-заглушка: хук его не касается).
	key, err := kaverytx.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	pchain, err := chainclient.NewClient([]chainclient.NodeConfig{{Name: "n1", URL: "http://127.0.0.1:1"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	paySvc := payout.New(st, pchain, key, key.Address())

	svc := NewService(st, cache.NewMem(), memDeviceVerifier{}, &capturePublisher{}, testUUID)
	svc.SetRewardSink(paySvc)

	// Игрок с привязанным адресом кошелька и игрок без адреса.
	if err := st.CreateUser(&model.User{ID: "p-addr", DeviceID: "dev-p-addr", Reputation: 100,
		KaveryAddress: payoutPlayerAddr, Settings: model.UserSettings{RadarRadiusM: 300}}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateUser(&model.User{ID: "p-noaddr", DeviceID: "dev-p-noaddr", Reputation: 100,
		Settings: model.UserSettings{RadarRadiusM: 300}}); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	// Спавн → аттестация → payout queued (адрес есть).
	sp1, err := spawner.Create("p-addr", center, now)
	if err != nil {
		t.Fatalf("спавн 1: %v", err)
	}
	res1, err := svc.Submit("p-addr", validRequest(sp1, sp1.CreatedAt), "ip", 1)
	if err != nil || !res1.Accepted {
		t.Fatalf("аттестация 1: %v", err)
	}
	// Второй спавн создаём ПОСЛЕ аттестации первого: claimed-осколки
	// не мешают анти-кластеру (активных осколков рядом нет).
	sp2, err := spawner.Create("p-noaddr", center, now.Add(time.Second))
	if err != nil {
		t.Fatalf("спавн 2: %v", err)
	}
	res2, err := svc.Submit("p-noaddr", validRequest(sp2, sp2.CreatedAt), "ip", 1)
	if err != nil || !res2.Accepted {
		t.Fatalf("аттестация 2: %v", err)
	}

	// С адресом → queued на сумму начисленной награды (1 000 000 нит = 1 KERY).
	ps := st.PayoutsByUser("p-addr")
	if len(ps) != 1 {
		t.Fatalf("выплат p-addr: %d", len(ps))
	}
	if ps[0].Status != model.PayoutStatusQueued ||
		ps[0].Address != payoutPlayerAddr ||
		ps[0].AmountNit != res1.Reward || ps[0].AmountNit != 1_000_000 {
		t.Fatalf("payout p-addr: %+v (reward %d)", ps[0], res1.Reward)
	}
	// Без адреса → pending_address, адрес пуст.
	ps2 := st.PayoutsByUser("p-noaddr")
	if len(ps2) != 1 {
		t.Fatalf("выплат p-noaddr: %d", len(ps2))
	}
	if ps2[0].Status != model.PayoutStatusPendingAddress ||
		ps2[0].Address != "" || ps2[0].AmountNit != 1_000_000 {
		t.Fatalf("payout p-noaddr: %+v", ps2[0])
	}
}

// Без хука (SetRewardSink не вызван) аттестации работают как раньше —
// выплат нет.
func TestSubmitWithoutRewardSinkNoPayouts(t *testing.T) {
	center := model.GeoPoint{Lat: 55.75, Lng: 37.61}
	st := mem.New()
	osm := &testOSM{center: center}
	spawner := spawn.NewService(st, cache.NewMem(), osm, st.Zones, testUUID, 1_000_000, 3.0)
	svc := NewService(st, cache.NewMem(), memDeviceVerifier{}, nil, testUUID)
	if err := st.CreateUser(&model.User{ID: "p-plain", DeviceID: "dev-p-plain", Reputation: 100,
		Settings: model.UserSettings{RadarRadiusM: 300}}); err != nil {
		t.Fatal(err)
	}
	sp, err := spawner.Create("p-plain", center, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.Submit("p-plain", validRequest(sp, sp.CreatedAt), "ip", 1); err != nil {
		t.Fatalf("аттестация: %v", err)
	}
	if ps := st.PayoutsByUser("p-plain"); len(ps) != 0 {
		t.Fatalf("без хука созданы выплаты: %+v", ps)
	}
}
