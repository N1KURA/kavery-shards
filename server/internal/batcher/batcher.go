// Package batcher — батч-фиксация аттестаций в Kavery (ТЗ v1.1, раздел 3.7 и 8):
// раз в минуту Меркл-корень пачки pending-аттестаций уходит self-Transfer'ом
// с data ≤1000 байт; статус включения проверяется через GET /api/tx/:id.
package batcher

import (
        "context"
        "crypto/sha256"
        "encoding/hex"
        "encoding/json"
        "errors"
        "fmt"
        "log"
        "time"

        "shards/internal/chainclient"
        "shards/internal/kaverytx"
        "shards/internal/model"
        "shards/internal/store"
)

// Payload — содержимое data-поля батча (поле data ≤1000 байт, ТЗ 3.7).
// Формат стабильный: v:1, root, seqFrom..seqTo, count, ts.
type Payload struct {
        V       int    `json:"v"`        // версия формата фиксации
        Root    string `json:"root"`     // Меркл-корень (hex 64)
        SeqFrom int64  `json:"seq_from"` // окно порядковых номеров
        SeqTo   int64  `json:"seq_to"`
        Count   int    `json:"count"`
        Ts      int64  `json:"ts"` // мс
}

// Publisher — для события batch:included (ТЗ 3.6).
type Publisher interface {
        PublishBatchIncluded(batchID int64, blockHeight uint64)
}

// Batcher.
type Batcher struct {
        store    store.Store
        chain    *chainclient.Client
        pub      Publisher
        interval time.Duration
        maxPer   int
        seq      int64
}

// New — interval: 1 минута по ТЗ; maxPer: максимум аттестаций в пачке.
func New(st store.Store, chain *chainclient.Client, pub Publisher, interval time.Duration, maxPer int) *Batcher {
        return &Batcher{store: st, chain: chain, pub: pub, interval: interval, maxPer: maxPer}
}

// Run — цикл раз в interval (блокирует; запускать в горутине).
func (b *Batcher) Run(ctx context.Context) {
        ticker := time.NewTicker(b.interval)
        defer ticker.Stop()
        for {
                select {
                case <-ctx.Done():
                        return
                case <-ticker.C:
                        if err := b.Tick(ctx); err != nil {
                                log.Printf("[batcher] ошибка тика: %v", err)
                        }
                }
        }
}

// Tick — один цикл фиксации (публично — для тестов и ручного запуска).
func (b *Batcher) Tick(ctx context.Context) error {
        pending, err := b.store.PendingAttestations(b.maxPer)
        if err != nil {
                return err
        }
        if len(pending) == 0 {
                return nil
        }

        // Листья: SHA256(id ‖ ":" ‖ nullifier) — публично проверяемая привязка
        // аттестации к nullifier без раскрытия координат.
        leaves := make([]string, len(pending))
        for i, a := range pending {
                leaves[i] = leafHex(a)
        }
        root := kaverytx.MerkleRoot(leaves)

        batchID, err := b.store.NextBatchID()
        if err != nil {
                return err
        }
        seqFrom := b.seq + 1
        seqTo := b.seq + int64(len(pending))

        p := Payload{V: 1, Root: root, SeqFrom: seqFrom, SeqTo: seqTo, Count: len(pending), Ts: time.Now().UnixMilli()}
        dataRaw, err := json.Marshal(p)
        if err != nil {
                return err
        }
        // ТЗ 3.7: data ≤1000 байт (hex-значение в поле data).
        if len(dataRaw) > 500 {
                return fmt.Errorf("payload батча %d байт > 500 (data hex ≤1000)", len(dataRaw))
        }
        dataHex := fmt.Sprintf("%x", dataRaw)

        signed, err := b.chain.SubmitTx(ctx, dataHex)
        if err != nil {
                return fmt.Errorf("submit: %w", err)
        }

        b.seq = seqTo
        batch := &model.Batch{
                ID:                batchID,
                MerkleRoot:        root,
                TxHash:            signed.ID, // Kavery: id транзакции = SHA256(payload) (tx.rs:484)
                TxID:              signed.ID,
                AttestationsCount: len(pending),
                SeqFrom:           seqFrom,
                SeqTo:             seqTo,
        }
        if err := b.store.CreateBatch(batch); err != nil {
                return err
        }
        if err := b.store.MarkAttestationsBatched(idsOf(pending), batchID); err != nil {
                return err
        }
        log.Printf("[batcher] батч #%d: %d аттестаций, root=%s, tx=%s → ожидание блока",
                batchID, len(pending), root[:12], signed.ID[:12])

        // Опрос включения (каденс блока Kavery ~8 с; окно с запасом).
        st, err := b.chain.WaitTx(ctx, signed.ID, 90*time.Second)
        if err != nil {
                return fmt.Errorf("wait: %w", err)
        }
        if st != nil && !st.InMempool && st.Found {
                now := time.Now().UTC()
                batch.IncludedAt = &now
                batch.BlockHeight = int64(st.BlockHeight)
                if err := b.store.UpdateBatch(batch); err != nil {
                        return err
                }
                if err := b.store.SetAttestationIncluded(batchID, now, int64(st.BlockHeight)); err != nil {
                        return err
                }
                log.Printf("[batcher] батч #%d включён в блок %d (подтверждений %d)",
                        batchID, st.BlockHeight, st.Confirmations)
                if b.pub != nil {
                        b.pub.PublishBatchIncluded(batchID, st.BlockHeight)
                }
        }
        return nil
}

func idsOf(att []*model.Attestation) []string {
        out := make([]string, len(att))
        for i, a := range att {
                out[i] = a.ID
        }
        return out
}

// leafHex — лист Меркла: SHA256(attestation_id + ":" + nullifier), hex.
// Формула публичная: любой может пересчитать корень по списку ID+nullifier
// из открытых аттестаций и сверить с data-полем транзакции.
func leafHex(a *model.Attestation) string {
        h := sha256.Sum256([]byte(a.ID + ":" + a.Nullifier))
        return hex.EncodeToString(h[:])
}

var ErrNoChain = errors.New("batcher: chain client не настроен")
