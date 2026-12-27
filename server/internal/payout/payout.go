// Package payout — выплаты KERY игрокам (без правок ядра Kavery и батчей).
//
// Поток: принятая аттестация → payout-запись (зеркало награды в PostgreSQL) →
// serialized воркер переводит KERY с выплатного адреса (PAYOUT_KEY_HEX /
// PAYOUT_ADDR) на users.kavery_address обычным Transfer'ом с fee=0 и пустым
// data. Nonce берётся из узла (GET /api/nonce/:addr), отправка POST /api/tx,
// включение проверяется GET /api/tx/:id — тот же контур, что у батчей;
// достаточно одного узла n1, который формирует блоки (кворум/пиры не нужны).
//
// Отказоустойчивость:
//   - env не заданы → выплаты выключены (graceful skip), батчи как раньше;
//   - узел недоступен → payout остаётся в queued, попытка не сжигается;
//   - ошибка отправки/таймаут включения → attempts+1, ретрай с backoff,
//     после PAYOUT_MAX_ATTEMPTS (по умолчанию 5) → failed + лог;
//   - tx_hash сохраняется сразу после приёма tx узлом: после рестарта
//     воркер сначала проверяет статус сохранённой tx — двойная выплата
//     исключена (упавший после POST процесс не отправит перевод повторно);
//   - агрегация: все queued-выплаты одного игрока на один адрес уходят
//     одним переводом (сумма) — меньше транзакций.
package payout

import (
        "context"
        "errors"
        "fmt"
        "log"
        "net/http"
        "strings"
        "time"

        "shards/internal/chainclient"
        "shards/internal/kaverytx"
        "shards/internal/model"
        "shards/internal/store"
)

const (
        // NitPerKery — 1 KERY = 1 000 000 нит (базовая награда REWARD_NIT).
        NitPerKery = 1_000_000

        // DefaultMaxAttempts — попыток на payout до статуса failed (ТЗ: «после N, например 5»).
        DefaultMaxAttempts = 5
        // DefaultWaitTimeout — окно ожидания включения tx (каденс блока ~8 с).
        DefaultWaitTimeout = 90 * time.Second
        // DefaultPoll — базовый интервал опроса очереди воркером.
        DefaultPoll = 15 * time.Second

        maxQueueBatch = 200
        maxErrorLen   = 300
        idShort       = 12
)

// ErrDisabled — выплаты не настроены (PAYOUT_KEY_HEX/KAVERY_NODES не заданы).
var ErrDisabled = errors.New("payout: выплаты отключены (PAYOUT_KEY_HEX не задан)")

// Service — записи выплат + serialized воркер отправки.
type Service struct {
        store store.Store
        chain *chainclient.Client
        key   *kaverytx.Key
        from  string

        maxAttempts int
        wait        time.Duration
        poll        time.Duration

        now     func() time.Time
        backoff time.Duration // пауза после неудачной попытки (читает Run)
}

// New — chain: клиент к узлам Kavery, собранный С выплатным ключом
// (chainclient.NewClient(nodes, key)); from: адрес выплатного ключа.
func New(st store.Store, chain *chainclient.Client, key *kaverytx.Key, from string) *Service {
        return &Service{
                store:       st,
                chain:       chain,
                key:         key,
                from:        from,
                maxAttempts: DefaultMaxAttempts,
                wait:        DefaultWaitTimeout,
                poll:        DefaultPoll,
                now:         time.Now,
        }
}

// WithMaxAttempts / WithWaitTimeout / WithPoll / WithNow — параметры для тестов.
func (s *Service) WithMaxAttempts(n int) *Service {
        if n > 0 {
                s.maxAttempts = n
        }
        return s
}

func (s *Service) WithWaitTimeout(d time.Duration) *Service {
        if d > 0 {
                s.wait = d
        }
        return s
}

func (s *Service) WithPoll(d time.Duration) *Service {
        if d > 0 {
                s.poll = d
        }
        return s
}

func (s *Service) WithNow(f func() time.Time) *Service {
        if f != nil {
                s.now = f
        }
        return s
}

// Enabled — выплаты включены (ключ и узлы на месте). Nil-safe.
func (s *Service) Enabled() bool { return s != nil && s.chain != nil && s.key != nil }

// ── Хук создания выплаты (attestation.RewardSink) ──

// OnAttestationRewarded — вызывается attestation.Service после начисления
// баланса в PostgreSQL за принятую аттестацию. Сумма — реально начисленная
// награда (для обычных осколков это REWARD_NIT = 1 KERY; партнёрские — с
// множителем: payout зеркалит баланс). Адрес — users.kavery_address:
// есть → queued; нет → pending_address (ждёт PATCH /api/v1/me/wallet).
func (s *Service) OnAttestationRewarded(userID string, amountNit int64, kaveryAddress string) {
        if !s.Enabled() || amountNit <= 0 {
                return
        }
        addr := strings.TrimSpace(kaveryAddress)
        status := model.PayoutStatusPendingAddress
        if addr != "" {
                status = model.PayoutStatusQueued
        }
        p := &model.Payout{
                UserID:    userID,
                Address:   addr,
                AmountNit: amountNit,
                Status:    status,
                CreatedAt: s.now().UTC(),
        }
        if err := s.store.CreatePayout(p); err != nil {
                log.Printf("[payout] payout не создан (user=%s, %d нит): %v", userID, amountNit, err)
                return
        }
        log.Printf("[payout] payout #%d: user=%s, %d нит, status=%s", p.ID, userID, amountNit, status)
}

// ── Хук привязки адреса (PATCH /api/v1/me/wallet) ──

// QueueForAddress — при появлении/смене адреса кошелька все
// pending_address-выплаты игрока получают адрес и уходят в queued.
func (s *Service) QueueForAddress(userID, address string) {
        if s == nil || !s.Enabled() {
                return
        }
        n, err := s.store.QueuePendingPayouts(userID, strings.TrimSpace(address))
        if err != nil {
                log.Printf("[payout] pending_address → queued (user=%s): %v", userID, err)
                return
        }
        if n > 0 {
                log.Printf("[payout] адрес привязан: %d выплат user=%s → queued", n, userID)
        }
}

// ── Воркер: одна сериализованная очередь, одна tx за раз ──

// Run — цикл воркера (запускать в горутине). Опрос очереди раз в poll;
// после неудачной отправки — backoff (растёт с числом попыток).
func (s *Service) Run(ctx context.Context) {
        if !s.Enabled() {
                return
        }
        log.Printf("[payout] воркер запущен: from=%s, одна tx за раз, опрос %s", s.from, s.poll)
        for {
                if err := s.Tick(ctx); err != nil {
                        log.Printf("[payout] тик: %v", err)
                }
                d := s.poll
                if s.backoff > d {
                        d = s.backoff
                }
                s.backoff = 0
                select {
                case <-ctx.Done():
                        return
                case <-time.After(d):
                }
        }
}

// Tick — один шаг очереди (публично — для тестов и ручного запуска):
// берёт старейшую queued-запись, агрегирует queued того же игрока на тот же
// адрес и либо завершает незавершённую отправку, либо создаёт новую tx.
func (s *Service) Tick(ctx context.Context) error {
        if !s.Enabled() {
                return ErrDisabled
        }
        queued, err := s.store.QueuedPayouts(maxQueueBatch)
        if err != nil {
                return err
        }
        if len(queued) == 0 {
                return nil
        }
        first := queued[0]

        var group []*model.Payout
        if first.TxHash != "" {
                // Незавершённая отправка: продолжаем ТОЛЬКО записи с тем же
                // tx_hash — сумма tx должна совпадать с набором записей.
                for _, p := range queued {
                        if p.UserID == first.UserID && p.Address == first.Address && p.TxHash == first.TxHash {
                                group = append(group, p)
                        }
                }
                return s.settle(ctx, group)
        }
        // Новая отправка: агрегируем все queued одного игрока на один адрес.
        for _, p := range queued {
                if p.UserID == first.UserID && p.Address == first.Address {
                        group = append(group, p)
                }
        }
        return s.send(ctx, group)
}

// settle — у незавершённой отправки: проверить сохранённую tx (включена /
// мемпул / выпала) и завершить группу соответственно.
func (s *Service) settle(ctx context.Context, group []*model.Payout) error {
        txID := group[0].TxHash
        st, err := s.chain.TxStatus(ctx, txID)
        switch {
        case err == nil && st.Found && !st.InMempool:
                s.markSent(group, txID, int64(st.BlockHeight))
        case err == nil && st.Found && st.InMempool:
                st2, werr := s.chain.WaitTx(ctx, txID, s.wait)
                if werr == nil && st2 != nil && st2.Found && !st2.InMempool {
                        s.markSent(group, txID, int64(st2.BlockHeight))
                        return nil
                }
                if isNodeDown(werr) {
                        s.deferForNode(group[0], werr)
                        return nil
                }
                s.fail(group, fmt.Errorf("tx %s не включена за %s (мемпул)", shortID(txID), s.wait))
        case isNodeDown(err):
                s.deferForNode(group[0], err)
        case isNotFound(err):
                // tx выпала из мемпула — отправляем заново (та же группа, та же сумма).
                return s.send(ctx, group)
        default:
                s.fail(group, err)
        }
        return nil
}

// send — сформировать и отправить Transfer для группы queued-записей.
func (s *Service) send(ctx context.Context, group []*model.Payout) error {
        amount := int64(0)
        for _, p := range group {
                amount += p.AmountNit
        }
        if amount <= 0 || group[0].Address == "" {
                s.fail(group, errors.New("queued-запись без адреса получателя или с нулевой суммой"))
                return nil
        }
        signed, err := s.chain.SubmitTransfer(ctx, s.key, group[0].Address, uint64(amount), 0)
        if err != nil {
                if isNodeDown(err) {
                        s.deferForNode(group[0], err)
                        return nil
                }
                s.fail(group, err)
                return nil
        }
        // tx_hash пишем ДО ожидания включения (как у батчей): рестарт между
        // POST и включением не приведёт к повторной отправке.
        for _, p := range group {
                p.TxHash = signed.ID
                if err := s.store.UpdatePayout(p); err != nil {
                        log.Printf("[payout] tx_hash #%d: %v", p.ID, err)
                }
        }
        log.Printf("[payout] отправлен Transfer %d нит → %s, tx %s (записей %d)",
                amount, group[0].Address, shortID(signed.ID), len(group))

        st, err := s.chain.WaitTx(ctx, signed.ID, s.wait)
        if err == nil && st != nil && st.Found && !st.InMempool {
                s.markSent(group, signed.ID, int64(st.BlockHeight))
                return nil
        }
        if isNodeDown(err) {
                s.deferForNode(group[0], err)
                return nil
        }
        s.fail(group, fmt.Errorf("tx %s не включена за %s", shortID(signed.ID), s.wait))
        return nil
}

// markSent — группа включена в блок: status=sent, tx_hash, block_height, sent_at.
func (s *Service) markSent(group []*model.Payout, txID string, block int64) {
        now := s.now().UTC()
        amount := int64(0)
        for _, p := range group {
                amount += p.AmountNit
                p.Status = model.PayoutStatusSent
                p.TxHash = txID
                p.BlockHeight = block
                p.Error = ""
                p.SentAt = &now
                if err := s.store.UpdatePayout(p); err != nil {
                        log.Printf("[payout] sent #%d: %v", p.ID, err)
                }
        }
        log.Printf("[payout] выплачено %d нит → %s: tx %s, блок %d, записей %d",
                amount, group[0].Address, shortID(txID), block, len(group))
}

// fail — ошибка отправки/таймаут: attempts+1, ретрай с backoff; после
// maxAttempts → failed + лог. Узел при этом продолжает работать с батчами.
func (s *Service) fail(group []*model.Payout, cause error) {
        if len(group) == 0 {
                return
        }
        msg := truncateErr(cause)
        for _, p := range group {
                p.Attempts++
                p.Error = msg
                if p.Attempts >= s.maxAttempts {
                        p.Status = model.PayoutStatusFailed
                        log.Printf("[payout] payout #%d → FAILED после %d попыток: %v", p.ID, p.Attempts, cause)
                } else {
                        s.backoff = s.backoffFor(p.Attempts)
                }
                if err := s.store.UpdatePayout(p); err != nil {
                        log.Printf("[payout] update #%d: %v", p.ID, err)
                }
        }
        if group[0].Status != model.PayoutStatusFailed {
                log.Printf("[payout] попытка %d/%d не удалась (payout #%d): %v",
                        group[0].Attempts, s.maxAttempts, group[0].ID, cause)
        }
}

// deferForNode — узел недоступен: остаётся в queued, попытка не сжигается,
// повтор позже; батчи при этом продолжают работать.
func (s *Service) deferForNode(p *model.Payout, cause error) {
        log.Printf("[payout] узел недоступен — payout #%d остаётся в queued: %v", p.ID, cause)
        s.backoff = s.poll
}

func (s *Service) backoffFor(attempts int) time.Duration {
        d := s.poll * time.Duration(attempts)
        if d > 5*time.Minute {
                d = 5 * time.Minute
        }
        return d
}

// ── классификация ошибок узла ──

// isNodeDown — транспорт/нет здоровых узлов/5xx/отмена контекста: повтор
// позже без сжигания попытки.
func isNodeDown(err error) bool {
        if err == nil {
                return false
        }
        if errors.Is(err, chainclient.ErrNodeUnavailable) ||
                errors.Is(err, context.Canceled) ||
                errors.Is(err, context.DeadlineExceeded) {
                return true
        }
        var he *chainclient.HTTPStatusError
        return errors.As(err, &he) && he.Status >= 500
}

// isNotFound — 404: tx не найдена (в цепи и мемпуле) — «выпала», можно
// отправлять заново (api.rs tx_by_id: 404 «транзакция не найдена»).
func isNotFound(err error) bool {
        var he *chainclient.HTTPStatusError
        return errors.As(err, &he) && he.Status == http.StatusNotFound
}

func shortID(id string) string {
        if len(id) > idShort {
                return id[:idShort]
        }
        return id
}

func truncateErr(err error) string {
        s := err.Error()
        if len(s) > maxErrorLen {
                return s[:maxErrorLen]
        }
        return s
}
