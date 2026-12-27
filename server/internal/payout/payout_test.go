// Тесты выплатного воркера с мок-узлом Kavery 1.5.11.x: nonce, успешная
// отправка, ретрай, failed, недоступность узла, агрегация, повтор после
// «выпадения» tx и после рестарта (без двойной выплаты).
package payout

import (
        "bytes"
        "context"
        "encoding/json"
        "fmt"
        "net/http"
        "net/http/httptest"
        "strings"
        "sync"
        "testing"
        "time"

        "shards/internal/chainclient"
        "shards/internal/kaverytx"
        "shards/internal/model"
        "shards/internal/store/mem"
)

var playerAddr = "0x" + strings.Repeat("ab", 20)

// mockTx — подписанная tx (POST /api/tx), как её видит узел.
type mockTx struct {
        ID     string `json:"id"`
        From   string `json:"from"`
        To     string `json:"to"`
        Amount uint64 `json:"amount"`
        Fee    uint64 `json:"fee"`
        Nonce  uint64 `json:"nonce"`
}

// mockNode — мок узла Kavery (поведение api.rs 1.5.11.12):
//   - GET /api/stats — высота/tip_hash;
//   - GET /api/nonce/:addr — nonce аккаунта + tx в мемпуле;
//   - POST /api/tx — {accepted:true,id} или отклонение;
//   - GET /api/tx/:id — 200 включена / 200 мемпул / 404 не найдена.
type mockNode struct {
        mu        sync.Mutex
        srv       *httptest.Server
        height    uint64
        nonceAcc  uint64
        mempool   map[string]*mockTx
        blocks    map[string]uint64
        accepted  []*mockTx
        reject    bool            // POST → accepted:false
        autoInc   bool            // POST → tx сразу включается в блок
        pollInc   int             // включать tx на N-м опросе статуса (0 — никогда)
        pollsSeen map[string]int
        posts     int // всего POST /api/tx (включая отклонённые)
}

func newMockNode(t *testing.T) *mockNode {
        t.Helper()
        n := &mockNode{
                mempool:   map[string]*mockTx{},
                blocks:    map[string]uint64{},
                pollsSeen: map[string]int{},
        }
        mux := http.NewServeMux()
        mux.HandleFunc("/api/stats", func(w http.ResponseWriter, _ *http.Request) {
                n.mu.Lock()
                defer n.mu.Unlock()
                fmt.Fprintf(w, `{"height":%d,"tip_hash":"mock-tip","name":"n1"}`, n.height+1)
        })
        mux.HandleFunc("/api/nonce/", func(w http.ResponseWriter, r *http.Request) {
                addr := strings.TrimPrefix(r.URL.Path, "/api/nonce/")
                n.mu.Lock()
                defer n.mu.Unlock()
                mp := 0
                for _, tx := range n.mempool {
                        if tx.From == addr {
                                mp++
                        }
                }
                fmt.Fprintf(w, `{"addr":%q,"nonce":%d}`, addr, n.nonceAcc+uint64(mp))
        })
        mux.HandleFunc("/api/tx", func(w http.ResponseWriter, r *http.Request) {
                if r.Method != http.MethodPost {
                        http.Error(w, `{"error":"method"}`, http.StatusMethodNotAllowed)
                        return
                }
                var tx mockTx
                _ = json.NewDecoder(r.Body).Decode(&tx)
                n.mu.Lock()
                defer n.mu.Unlock()
                n.posts++
                if n.reject {
                        w.Write([]byte(`{"accepted":false,"error":"мок-узел отклонил транзакцию"}`))
                        return
                }
                n.mempool[tx.ID] = &tx
                n.accepted = append(n.accepted, &tx)
                if n.autoInc {
                        n.includeLocked(&tx)
                }
                w.Write([]byte(fmt.Sprintf(`{"accepted":true,"id":%q}`, tx.ID)))
        })
        mux.HandleFunc("/api/tx/", func(w http.ResponseWriter, r *http.Request) {
                id := strings.TrimPrefix(r.URL.Path, "/api/tx/")
                n.mu.Lock()
                defer n.mu.Unlock()
                if n.pollInc > 0 {
                        if tx, inMp := n.mempool[id]; inMp {
                                n.pollsSeen[id]++
                                if n.pollsSeen[id] >= n.pollInc {
                                        n.includeLocked(tx)
                                }
                        }
                }
                if h, ok := n.blocks[id]; ok {
                        fmt.Fprintf(w, `{"mempool":false,"block_hash":"0xdeadbeef","block_height":%d,"confirmations":1}`, h)
                        return
                }
                if _, ok := n.mempool[id]; ok {
                        w.Write([]byte(`{"mempool":true}`))
                        return
                }
                http.Error(w, `{"error":"транзакция не найдена"}`, http.StatusNotFound)
        })
        n.srv = httptest.NewServer(mux)
        t.Cleanup(n.srv.Close)
        return n
}

// includeLocked — включить tx в блок (нужен под мьютексом).
func (n *mockNode) includeLocked(tx *mockTx) {
        delete(n.mempool, tx.ID)
        n.height++
        n.blocks[tx.ID] = n.height
        n.nonceAcc++
}

// include — узел включил tx в блок (симуляция валидатора).
func (n *mockNode) include(id string) {
        n.mu.Lock()
        defer n.mu.Unlock()
        if tx, ok := n.mempool[id]; ok {
                n.includeLocked(tx)
        }
}

// drop — tx выпала из мемпула (узел отвечает 404).
func (n *mockNode) drop(id string) {
        n.mu.Lock()
        defer n.mu.Unlock()
        delete(n.mempool, id)
}

func (n *mockNode) last() *mockTx {
        n.mu.Lock()
        defer n.mu.Unlock()
        if len(n.accepted) == 0 {
                return nil
        }
        return n.accepted[len(n.accepted)-1]
}

func (n *mockNode) postCount() int {
        n.mu.Lock()
        defer n.mu.Unlock()
        return n.posts
}

// newPayoutHarness — сервис выплат на mem-сторе с мок-узлом n1.
func newPayoutHarness(t *testing.T, autoInc bool) (*Service, *mockNode, *mem.Store) {
        t.Helper()
        node := newMockNode(t)
        node.autoInc = autoInc
        key, err := kaverytx.NewKeyFromSeed(bytes.Repeat([]byte{7}, 32))
        if err != nil {
                t.Fatal(err)
        }
        chain, err := chainclient.NewClient([]chainclient.NodeConfig{{Name: "n1", URL: node.srv.URL}}, key)
        if err != nil {
                t.Fatal(err)
        }
        st := mem.New()
        svc := New(st, chain, key, key.Address()).
                WithMaxAttempts(3).
                WithWaitTimeout(300 * time.Millisecond).
                WithPoll(time.Hour) // backoff не должен влиять на прямые вызовы Tick
        return svc, node, st
}

// ── создание payout ──

func TestAttestationPayoutQueuedAndPending(t *testing.T) {
        svc, _, st := newPayoutHarness(t, true)
        svc.OnAttestationRewarded("u-addr", 1_000_000, playerAddr)
        svc.OnAttestationRewarded("u-noaddr", 1_000_000, "   ")

        ps := st.PayoutsByUser("u-addr")
        if len(ps) != 1 {
                t.Fatalf("выплат с адресом: %d", len(ps))
        }
        p := ps[0]
        if p.Status != model.PayoutStatusQueued || p.Address != playerAddr || p.AmountNit != 1_000_000 || p.ID == 0 {
                t.Fatalf("payout с адресом: %+v", p)
        }
        ps = st.PayoutsByUser("u-noaddr")
        if len(ps) != 1 {
                t.Fatalf("выплат без адреса: %d", len(ps))
        }
        p = ps[0]
        if p.Status != model.PayoutStatusPendingAddress || p.Address != "" || p.AmountNit != 1_000_000 {
                t.Fatalf("payout без адреса: %+v", p)
        }
        // Нулевая/отрицательная сумма — запись не создаётся.
        svc.OnAttestationRewarded("u-zero", 0, playerAddr)
        if n := len(st.PayoutsByUser("u-zero")); n != 0 {
                t.Fatalf("нулевая награда создала payout: %d", n)
        }
}

// QueueForAddress: pending_address → queued с проставленным адресом.
func TestQueueForAddress(t *testing.T) {
        svc, _, st := newPayoutHarness(t, true)
        svc.OnAttestationRewarded("u-1", 1_000_000, "")
        svc.OnAttestationRewarded("u-1", 1_000_000, "")
        svc.OnAttestationRewarded("u-other", 500_000, "")

        svc.QueueForAddress("u-1", playerAddr)

        mine := st.PayoutsByUser("u-1")
        if len(mine) != 2 {
                t.Fatalf("выплат: %d", len(mine))
        }
        for _, p := range mine {
                if p.Status != model.PayoutStatusQueued || p.Address != playerAddr {
                        t.Fatalf("не переведена в queued: %+v", p)
                }
        }
        other := st.PayoutsByUser("u-other")
        if other[0].Status != model.PayoutStatusPendingAddress {
                t.Fatalf("чужая запись затронута: %+v", other[0])
        }
}

// ── воркер ──

// Успех: Transfer с nonce из узла, fee=0, data пусто; запись → sent.
func TestWorkerSendAndInclude(t *testing.T) {
        svc, node, st := newPayoutHarness(t, true)
        svc.OnAttestationRewarded("u-1", 1_000_000, playerAddr)

        if err := svc.Tick(context.Background()); err != nil {
                t.Fatalf("tick: %v", err)
        }
        p := st.PayoutsByUser("u-1")[0]
        if p.Status != model.PayoutStatusSent {
                t.Fatalf("статус: %s (error %s)", p.Status, p.Error)
        }
        if p.TxHash == "" || p.BlockHeight == 0 || p.SentAt == nil {
                t.Fatalf("sent-запись: %+v", p)
        }
        tx := node.last()
        if tx == nil {
                t.Fatal("tx не отправлена")
        }
        if tx.Nonce != 0 {
                t.Fatalf("nonce: %d, ожидался 0 (первая tx с выплатного адреса)", tx.Nonce)
        }
        if tx.Amount != 1_000_000 || tx.Fee != 0 || tx.To != playerAddr || tx.From != svc.from {
                t.Fatalf("tx: %+v (from %s)", tx, svc.from)
        }
}

// Tx в мемпуле → включается на опросе статуса: воркер дожидается и помечает sent.
func TestWorkerWaitsInclusion(t *testing.T) {
        svc, node, st := newPayoutHarness(t, false)
        node.pollInc = 1
        svc.OnAttestationRewarded("u-1", 2_000_000, playerAddr)

        if err := svc.Tick(context.Background()); err != nil {
                t.Fatalf("tick: %v", err)
        }
        p := st.PayoutsByUser("u-1")[0]
        if p.Status != model.PayoutStatusSent || p.BlockHeight == 0 {
                t.Fatalf("статус после ожидания: %s (error %s)", p.Status, p.Error)
        }
}

// Ретрай: отклонение узла → attempts+1; после maxAttempts → failed.
func TestWorkerRetryThenFailed(t *testing.T) {
        svc, node, st := newPayoutHarness(t, true)
        node.reject = true
        svc.OnAttestationRewarded("u-1", 1_000_000, playerAddr)

        ctx := context.Background()
        for i := 1; i <= 3; i++ {
                _ = svc.Tick(ctx)
                p := st.PayoutsByUser("u-1")[0]
                if p.Attempts != i {
                        t.Fatalf("тик %d: attempts=%d", i, p.Attempts)
                }
                if i < 3 && p.Status != model.PayoutStatusQueued {
                        t.Fatalf("тик %d: статус %s (ожидался queued)", i, p.Status)
                }
        }
        p := st.PayoutsByUser("u-1")[0]
        if p.Status != model.PayoutStatusFailed {
                t.Fatalf("статус после 3 попыток: %s", p.Status)
        }
        if !strings.Contains(p.Error, "отклонил") {
                t.Fatalf("error: %s", p.Error)
        }
        if node.postCount() != 3 {
                t.Fatalf("POST-ов: %d", node.postCount())
        }
}

// Узел недоступен → payout остаётся в queued, попытка не сжигается.
func TestWorkerNodeDownKeepsQueued(t *testing.T) {
        svc, node, st := newPayoutHarness(t, true)
        svc.OnAttestationRewarded("u-1", 1_000_000, playerAddr)
        node.srv.Close() // узел «упал» до тика

        _ = svc.Tick(context.Background())
        p := st.PayoutsByUser("u-1")[0]
        if p.Status != model.PayoutStatusQueued || p.Attempts != 0 {
                t.Fatalf("после недоступности узла: status=%s attempts=%d", p.Status, p.Attempts)
        }
        if p.Error != "" {
                t.Fatalf("error: %s", p.Error)
        }
}

// Агрегация: все queued одного игрока на один адрес — один перевод (сумма),
// остальные игроки ждут следующего тика (одна tx за раз).
func TestWorkerAggregatesSamePlayer(t *testing.T) {
        svc, node, st := newPayoutHarness(t, true)
        svc.OnAttestationRewarded("u-1", 1_000_000, playerAddr)
        svc.OnAttestationRewarded("u-1", 1_000_000, playerAddr)
        svc.OnAttestationRewarded("u-2", 1_000_000, "0x"+strings.Repeat("cd", 20))

        _ = svc.Tick(context.Background())
        if node.postCount() != 1 {
                t.Fatalf("POST-ов после первого тика: %d (ожидался 1)", node.postCount())
        }
        tx := node.last()
        if tx.Amount != 2_000_000 {
                t.Fatalf("сумма перевода: %d (ожидалась 2 000 000)", tx.Amount)
        }
        for _, p := range st.PayoutsByUser("u-1") {
                if p.Status != model.PayoutStatusSent || p.TxHash != tx.ID {
                        t.Fatalf("запись не помечена sent: %+v", p)
                }
        }
        if other := st.PayoutsByUser("u-2"); other[0].Status != model.PayoutStatusQueued {
                t.Fatalf("чужая запись ушла раньше очереди: %+v", other[0])
        }

        _ = svc.Tick(context.Background())
        if node.postCount() != 2 {
                t.Fatalf("POST-ов после второго тика: %d", node.postCount())
        }
        if p := st.PayoutsByUser("u-2")[0]; p.Status != model.PayoutStatusSent {
                t.Fatalf("u-2 не выплачена: %+v", p)
        }
}

// Таймаут включения → attempts+1, tx_hash сохранён; tx выпала из мемпула
// (узел отвечает 404) → повторная отправка без двойной выплаты.
func TestWorkerResubmitAfterDrop(t *testing.T) {
        svc, node, st := newPayoutHarness(t, false) // tx остаётся в мемпуле → таймаут
        svc.OnAttestationRewarded("u-1", 1_000_000, playerAddr)

        ctx := context.Background()
        _ = svc.Tick(ctx)
        p := st.PayoutsByUser("u-1")[0]
        if p.Attempts != 1 || p.Status != model.PayoutStatusQueued || p.TxHash == "" {
                t.Fatalf("после таймаута: %+v", p)
        }
        firstID := p.TxHash

        node.drop(firstID)   // tx выпала — GET /api/tx/:id → 404
        node.autoInc = true  // повторная отправка сразу включается
        _ = svc.Tick(ctx)

        p = st.PayoutsByUser("u-1")[0]
        if p.Status != model.PayoutStatusSent || p.BlockHeight == 0 {
                t.Fatalf("после повторной отправки: %+v", p)
        }
        if node.postCount() != 2 {
                t.Fatalf("POST-ов: %d (ожидалось 2)", node.postCount())
        }
        if p.TxHash == firstID {
                t.Fatal("повторная tx совпала с выпавшей (nonce не обновился?)")
        }
}

// Крэш-безопасность: процесс упал после POST, tx включилась без него.
// После рестарта воркер находит сохранённую tx и помечает sent — БЕЗ
// повторной отправки (двойная выплата исключена).
func TestWorkerSettleAfterRestart(t *testing.T) {
        svc, node, st := newPayoutHarness(t, false)
        svc.OnAttestationRewarded("u-1", 1_000_000, playerAddr)

        ctx := context.Background()
        _ = svc.Tick(ctx) // отправка + таймаут ожидания
        p := st.PayoutsByUser("u-1")[0]
        txID := p.TxHash
        if txID == "" || p.Attempts != 1 || p.Status != model.PayoutStatusQueued {
                t.Fatalf("после первого тика: %+v", p)
        }

        node.include(txID) // tx включена, пока воркер «не работал»
        _ = svc.Tick(ctx)

        p = st.PayoutsByUser("u-1")[0]
        if p.Status != model.PayoutStatusSent || p.TxHash != txID || p.BlockHeight == 0 {
                t.Fatalf("после рестарта: %+v", p)
        }
        if node.postCount() != 1 {
                t.Fatalf("двойная отправка: POST-ов %d", node.postCount())
        }
}
