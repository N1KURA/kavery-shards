// Тесты выплатного контура античита (ТЗ п.6): payout создаётся ТОЛЬКО для
// verified-аттестаций, при теневом бане queued/pending_address замораживаются.
package attestation

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"shards/internal/chainclient"
	"shards/internal/kaverytx"
	"shards/internal/model"
	"shards/internal/payout"
	"shards/internal/store/mem"
)

var payoutPlayerAddr = "0x" + strings.Repeat("ab", 20)

// newPayoutEnv — выплатный сервис на mem-хранилище (узел-заглушка: хук его
// не касается). Возвращает сервис и адрес игрока.
func newPayoutEnv(t *testing.T, st *mem.Store) (*payout.Service, string) {
	t.Helper()
	key, err := kaverytx.NewKeyFromSeed(bytes.Repeat([]byte{9}, 32))
	if err != nil {
		t.Fatal(err)
	}
	pchain, err := chainclient.NewClient([]chainclient.NodeConfig{{Name: "n1", URL: "http://127.0.0.1:1"}}, key)
	if err != nil {
		t.Fatal(err)
	}
	return payout.New(st, pchain, key, key.Address()), payoutPlayerAddr
}

// ensureUserAddr — игрок с привязанным адресом кошелька.
func ensureUserAddr(t *testing.T, e *envAttest, id, addr string) {
	t.Helper()
	if err := e.st.CreateUser(&model.User{ID: id, DeviceID: "dev-" + id, Reputation: 100,
		Flags: []string{}, KaveryAddress: addr, Settings: model.UserSettings{RadarRadiusM: 300}}); err != nil {
		t.Fatal(err)
	}
}

// payout без аттестации-основания отклоняется хуком (ТЗ п.6.1, обратная защита).
func TestPayoutHookRequiresAttestationID(t *testing.T) {
	e := newEnv(t)
	paySvc, _ := newPayoutEnv(t, e.st)
	paySvc.OnAttestationRewarded("u-x", 1_000_000, payoutPlayerAddr, "")
	if ps := e.st.PayoutsByUser("u-x"); len(ps) != 0 {
		t.Fatalf("payout без attestation_id создан: %+v", ps)
	}
	paySvc.OnAttestationRewarded("u-x", 1_000_000, payoutPlayerAddr, "att-42")
	ps := e.st.PayoutsByUser("u-x")
	if len(ps) != 1 || ps[0].AttestationID != "att-42" {
		t.Fatalf("payout с attestation_id: %+v", ps)
	}
}

// Теневой бан (ТЗ п.6.3): воркер не отправляет выплаты забаненного игрока,
// queued/pending_address → failed (заморожены до ручного разбора).
func TestShadowbanFreezesPayouts(t *testing.T) {
	e := newEnv(t)
	paySvc, addr := newPayoutEnv(t, e.st)
	ensureUserAddr(t, e, "p-ban", addr)

	// Две выплаты: queued (адрес есть) и pending_address.
	if err := e.st.CreatePayout(&model.Payout{UserID: "p-ban", Address: addr, AmountNit: 1_000_000,
		Status: model.PayoutStatusQueued, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.CreatePayout(&model.Payout{UserID: "p-ban", AmountNit: 500_000,
		Status: model.PayoutStatusPendingAddress, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	// Чужая выплата — не трогается.
	if err := e.st.CreatePayout(&model.Payout{UserID: "p-other", AmountNit: 1,
		Status: model.PayoutStatusQueued, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	// Тик воркера: игрок в теневом бане → заморозка, отправки нет.
	u, _ := e.st.UserByID("p-ban")
	u.ShadowBan = true
	if err := e.st.UpdateUser(u); err != nil {
		t.Fatal(err)
	}
	if err := paySvc.Tick(context.Background()); err != nil {
		t.Fatalf("tick: %v", err)
	}
	mine := e.st.PayoutsByUser("p-ban")
	if len(mine) != 2 {
		t.Fatalf("выплат: %d", len(mine))
	}
	for _, p := range mine {
		if p.Status != model.PayoutStatusFailed {
			t.Fatalf("payout не заморожен: %+v", p)
		}
	}
	other := e.st.PayoutsByUser("p-other")
	if len(other) != 1 || other[0].Status != model.PayoutStatusQueued {
		t.Fatalf("чужая выплата затронута: %+v", other)
	}
}
