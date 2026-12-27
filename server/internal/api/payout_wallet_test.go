// Тест выплатного хука PATCH /api/v1/me/wallet: при появлении адреса все
// pending_address-выплаты игрока переводятся в queued, чужие не трогаются.
package api

import (
        "bytes"
        "net/http"
        "net/http/httptest"
        "strings"
        "testing"
        "time"

        "shards/internal/attestation"
        "shards/internal/auth"
        "shards/internal/cache"
        "shards/internal/chainclient"
        "shards/internal/kaverytx"
        "shards/internal/model"
        "shards/internal/payout"
        "shards/internal/spawn"
        "shards/internal/store/mem"
        "shards/internal/ws"
)

var walletTestAddr = "0x" + strings.Repeat("cd", 20)

// newPayoutServer — контур MVP-1 на httptest с подключенными выплатами
// (payout.Service на mem-хранилище, узел-заглушка: хуки его не касаются).
func newPayoutServer(t *testing.T) (*httptest.Server, *mem.Store) {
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

        key, err := kaverytx.NewKeyFromSeed(bytes.Repeat([]byte{3}, 32))
        if err != nil {
                t.Fatal(err)
        }
        pchain, err := chainclient.NewClient([]chainclient.NodeConfig{{Name: "n1", URL: "http://127.0.0.1:1"}}, key)
        if err != nil {
                t.Fatal(err)
        }
        paySvc := payout.New(st, pchain, key, key.Address())
        attSvc.SetRewardSink(paySvc)

        deps := &Deps{
                Auth:    authSvc,
                Spawner: spawner,
                Att:     attSvc,
                Hub:     ws.NewHub(authSvc.ParseAccess),
                Store:   st,
                Batches: func(limit int) (any, error) { return st.Batches(limit) },
                // Выплаты: pending_address → queued при привязке адреса.
                OnWalletBound: paySvc.QueueForAddress,
                Metrics:       &Metrics{},
                Tracker:       NewIPTracker(),
        }
        srv := httptest.NewServer(deps.Handler())
        t.Cleanup(srv.Close)
        return srv, st
}

func TestWalletPatchQueuesPendingPayouts(t *testing.T) {
        srv, st := newPayoutServer(t)
        base := srv.URL

        // Регистрация игрока (аттестации были до привязки кошелька).
        resp, out := postJSON(t, base+"/api/v1/auth/register", "", map[string]any{
                "device_id":          "3f2504e0-4f89-41d3-9a0c-0305e82c3302",
                "device_attestation": "play-integrity-token-mock-xxxx",
        })
        if resp.StatusCode != http.StatusOK {
                t.Fatalf("register: %d %v", resp.StatusCode, out)
        }
        tok, _ := out["access_token"].(string)
        uid, _ := out["user"].(map[string]any)["id"].(string)
        if tok == "" || uid == "" {
                t.Fatalf("нет токена/игрока: %v", out)
        }

        // Две выплаты игрока ждут адреса + одна чужая (другой игрок).
        if err := st.CreatePayout(&model.Payout{UserID: uid, AmountNit: 1_000_000,
                Status: model.PayoutStatusPendingAddress, CreatedAt: time.Now().UTC()}); err != nil {
                t.Fatal(err)
        }
        if err := st.CreatePayout(&model.Payout{UserID: uid, AmountNit: 1_000_000,
                Status: model.PayoutStatusPendingAddress, CreatedAt: time.Now().UTC()}); err != nil {
                t.Fatal(err)
        }
        if err := st.CreatePayout(&model.Payout{UserID: "other-user", AmountNit: 500_000,
                Status: model.PayoutStatusPendingAddress, CreatedAt: time.Now().UTC()}); err != nil {
                t.Fatal(err)
        }

        // PATCH /api/v1/me/wallet — адрес появляется.
        resp, out = patchJSON(t, base+"/api/v1/me/wallet", tok, map[string]any{
                "kavery_address": walletTestAddr,
        })
        if resp.StatusCode != http.StatusOK {
                t.Fatalf("wallet: %d %v", resp.StatusCode, out)
        }

        mine := st.PayoutsByUser(uid)
        if len(mine) != 2 {
                t.Fatalf("выплат игрока: %d", len(mine))
        }
        for _, p := range mine {
                if p.Status != model.PayoutStatusQueued || p.Address != walletTestAddr {
                        t.Fatalf("payout не переведён в queued: %+v", p)
                }
        }
        other := st.PayoutsByUser("other-user")
        if len(other) != 1 || other[0].Status != model.PayoutStatusPendingAddress {
                t.Fatalf("чужая выплата затронута: %+v", other)
        }
}
