// Package chainclient — Chain Client MVP-1 (ТЗ v1.1, раздел 3.7):
// REST к Kavery 1.5.11.x, два узла (n1/n2) с переключением по tip_hash,
// отдельный ключ сервера Shards (НЕ валидаторский).
package chainclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"sync"
	"time"

	"shards/internal/kaverytx"
)

// ErrNodeUnavailable — узел недоступен (транспорт, нет здоровых узлов, 5xx):
// выплатный воркер оставляет payout в queued и повторяет позже без сжигания
// попытки; батчер просто повторит тик.
var ErrNodeUnavailable = errors.New("chainclient: узел Kavery недоступен")

// HTTPStatusError — узел ответил не-200 (в отличие от ErrNodeUnavailable —
// содержательный ответ: 404 «tx не найдена», 400 «tx отклонена»). 
type HTTPStatusError struct {
	Method string
	URL    string
	Status int
	Body   string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("%s %s: HTTP %d: %s", e.Method, e.URL, e.Status, truncate([]byte(e.Body), 200))
}

// NodeConfig — адрес узла Kavery (API-порт, по умолчанию 7000).
type NodeConfig struct {
	Name string // "n1"
	URL  string // "http://127.0.0.1:7000"
}

// Client — клиент к узлам Kavery.
type Client struct {
	mu    sync.Mutex
	nodes []NodeConfig
	http  *http.Client
	key   *kaverytx.Key
	nonce uint64
	// stats — последний разбор /api/stats каждого узла.
	stats map[string]*NodeStats
}

// NodeStats — снимок состояния узла (ТЗ 3.7: высота, tip_hash).
type NodeStats struct {
	Name      string `json:"name"`
	URL       string `json:"url"`
	Height    uint64 `json:"height"`
	TipHash   string `json:"tip_hash"`
	IsHealthy bool   `json:"is_healthy"`
}

// NewClient — key: отдельный адрес сервера Shards (не валидаторский, ТЗ 11.2).
func NewClient(nodes []NodeConfig, key *kaverytx.Key) (*Client, error) {
	if len(nodes) == 0 {
		return nil, errors.New("нужен хотя бы один узел Kavery")
	}
	if len(nodes) > 2 {
		nodes = nodes[:2] // ТЗ: два узла (n1, n2)
	}
	return &Client{
		nodes: nodes,
		http:  &http.Client{Timeout: 10 * time.Second},
		key:   key,
		stats: map[string]*NodeStats{},
	}, nil
}

// Address — адрес сервера Shards в цепи.
func (c *Client) Address() string { return c.key.Address() }

// RefreshStats — опрос всех узлов: /api/stats (высота, tip_hash).
// Используется и для выбора канонного узла (правило 1.5.11.12: выше высота;
// при равенстве — лексикографически меньший tip_hash).
func (c *Client) RefreshStats(ctx context.Context) map[string]*NodeStats {
	out := map[string]*NodeStats{}
	for _, n := range c.nodes {
		st := &NodeStats{Name: n.Name, URL: n.URL, IsHealthy: false}
		body, err := c.get(ctx, n.URL+"/api/stats")
		if err == nil {
			var raw struct {
				Height  uint64 `json:"height"`
				TipHash string `json:"tip_hash"`
			}
			if json.Unmarshal(body, &raw) == nil {
				st.Height = raw.Height
				st.TipHash = raw.TipHash
				st.IsHealthy = true
			}
		}
		out[n.Name] = st
	}
	c.mu.Lock()
	c.stats = out
	c.mu.Unlock()
	return out
}

// CanonicalNode — узел с канонной цепью по правилу Kavery 1.5.11.12:
// выше высота; при равной высоте — лексикографически меньший tip_hash.
func (c *Client) CanonicalNode(ctx context.Context) (NodeConfig, error) {
	stats := c.RefreshStats(ctx)
	var best *NodeStats
	for _, st := range stats {
		if !st.IsHealthy {
			continue
		}
		if best == nil {
			best = st
			continue
		}
		if st.Height > best.Height ||
			(st.Height == best.Height && st.TipHash != "" && st.TipHash < best.TipHash) {
			best = st
		}
	}
	if best == nil {
		return NodeConfig{}, fmt.Errorf("нет доступных узлов Kavery: %w", ErrNodeUnavailable)
	}
	for _, n := range c.nodes {
		if n.Name == best.Name {
			return n, nil
		}
	}
	return NodeConfig{}, errors.New("канонный узел не найден в конфигурации")
}

// SubmitTx — подпись и POST /api/tx в канонный узел.
// tx: самоперевод сервера с data (Меркл-корень батча, ТЗ 3.7) и amount=1 нит
// (правило «сумма > 0»); self-transfer списывает только fee=0 (state.rs).
// SubmitTx — подпись и POST /api/tx в канонный узел.
// tx: самоперевод сервера с data (Меркл-корень батча, ТЗ 3.7) и amount=1 нит
// (правило «сумма > 0»); self-transfer списывает только fee=0 (state.rs).
// Nonce берётся из цепи: GET /api/nonce/:addr = nonce аккаунта + tx в мемпуле
// (api.rs next_nonce) — несколько процессов сервера не конфликтуют.
func (c *Client) SubmitTx(ctx context.Context, dataHex string) (*kaverytx.SignedTx, error) {
	node, err := c.CanonicalNode(ctx)
	if err != nil {
		return nil, err
	}
	nonce, err := c.fetchNonce(ctx, node, c.key.Address())
	if err != nil {
		return nil, err
	}

	tx := &kaverytx.Tx{
		To: c.key.Address(),
		// Правило узла: «сумма перевода должна быть больше 0» — amount=1 нит;
		// self-transfer списывает только fee (state.rs), баланс неизменен.
		Amount:      1,
		Fee:         0,
		Nonce:       nonce,
		TimestampMS: uint64(time.Now().UnixMilli()),
		DataHex:     dataHex,
	}
	signed, err := tx.SignAndBuild(c.key)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(signed)
	if err != nil {
		return nil, err
	}
	resp, err := c.post(ctx, node.URL+"/api/tx", body)
	if err != nil {
		return nil, err
	}
	var ack struct {
		Accepted bool   `json:"accepted"`
		ID       string `json:"id"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(resp, &ack); err != nil {
		return nil, fmt.Errorf("узел вернул не-JSON: %w", err)
	}
	if !ack.Accepted {
		return nil, fmt.Errorf("узел отклонил транзакцию: %s", ack.Error)
	}
	return signed, nil
}

// SubmitTransfer — обычный Transfer (amount > 0, fee задаёт вызывающий
// слой; выплаты шлют fee=0) от имени key на адрес to, data пустое.
// Используется выплатным воркером: PAYOUT_KEY_HEX (PAYOUT_ADDR → адрес
// игрока). Nonce берётся из узла (GET /api/nonce/:addr = nonce аккаунта +
// tx в мемпуле) — так же, как для батчей; достаточно одного узла n1.
func (c *Client) SubmitTransfer(ctx context.Context, key *kaverytx.Key, to string, amount, fee uint64) (*kaverytx.SignedTx, error) {
	node, err := c.CanonicalNode(ctx)
	if err != nil {
		return nil, err
	}
	nonce, err := c.fetchNonce(ctx, node, key.Address())
	if err != nil {
		return nil, err
	}
	tx := &kaverytx.Tx{
		From:        key.Address(),
		To:          to,
		Amount:      amount,
		Fee:         fee,
		Nonce:       nonce,
		TimestampMS: uint64(time.Now().UnixMilli()),
	}
	signed, err := tx.SignAndBuild(key)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(signed)
	if err != nil {
		return nil, err
	}
	resp, err := c.post(ctx, node.URL+"/api/tx", body)
	if err != nil {
		return nil, err
	}
	var ack struct {
		Accepted bool   `json:"accepted"`
		ID       string `json:"id"`
		Error    string `json:"error"`
	}
	if err := json.Unmarshal(resp, &ack); err != nil {
		return nil, fmt.Errorf("узел вернул не-JSON: %w", err)
	}
	if !ack.Accepted {
		return nil, fmt.Errorf("узел отклонил транзакцию: %s", ack.Error)
	}
	return signed, nil
}

// fetchNonce — GET /api/nonce/:addr (api.rs: nonce аккаунта + мемпул).
func (c *Client) fetchNonce(ctx context.Context, node NodeConfig, addr string) (uint64, error) {
	body, err := c.get(ctx, node.URL+"/api/nonce/"+addr)
	if err != nil {
		return 0, err
	}
	var out struct {
		Nonce uint64 `json:"nonce"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return 0, err
	}
	return out.Nonce, nil
}

// TxStatus — GET /api/tx/:id (статус: мемпул или включена).
type TxStatus struct {
	InMempool     bool   `json:"mempool"`
	BlockHash     string `json:"block_hash"`
	BlockHeight   uint64 `json:"block_height"`
	Confirmations uint64 `json:"confirmations"`
	Found         bool   `json:"-"`
}

// WaitTx — опрос статуса до включения в блок (или тайм-аут).
func (c *Client) WaitTx(ctx context.Context, id string, timeout time.Duration) (*TxStatus, error) {
	deadline := time.Now().Add(timeout)
	for {
		st, err := c.TxStatus(ctx, id)
		if err != nil {
			return nil, err
		}
		if !st.InMempool && st.Found {
			return st, nil
		}
		if time.Now().After(deadline) {
			return st, nil
		}
		time.Sleep(2 * time.Second)
	}
}

// TxStatus — разбор GET /api/tx/:id.
func (c *Client) TxStatus(ctx context.Context, id string) (*TxStatus, error) {
	node, err := c.CanonicalNode(ctx)
	if err != nil {
		return nil, err
	}
	body, err := c.get(ctx, node.URL+"/api/tx/"+id)
	if err != nil {
		return nil, err
	}
	var st TxStatus
	if err := json.Unmarshal(body, &st); err != nil {
		return nil, err
	}
	st.Found = true
	return &st, nil
}

// ── HTTP-примитивы с фоллбеком на второй узел ──

func (c *Client) get(ctx context.Context, url string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNodeUnavailable, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNodeUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{Method: http.MethodGet, URL: url, Status: resp.StatusCode, Body: string(b)}
	}
	return b, nil
}

func (c *Client) post(ctx context.Context, url string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		// Фоллбек на второй узел (ТЗ 3.7: переключение по доступности).
		if alt := c.altNode(url); alt != "" {
			log.Printf("[chainclient] %s недоступен, фоллбек на %s", url, alt)
			return c.post(ctx, alt, body)
		}
		return nil, fmt.Errorf("%w: %v", ErrNodeUnavailable, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNodeUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &HTTPStatusError{Method: http.MethodPost, URL: url, Status: resp.StatusCode, Body: string(b)}
	}
	return b, nil
}

func (c *Client) altNode(failedURL string) string {
	for _, n := range c.nodes {
		if n.URL != failedURL {
			return n.URL
		}
	}
	return ""
}

func truncate(b []byte, n int) string {
	if len(b) <= n {
		return string(b)
	}
	return string(b[:n]) + "…"
}

// randJitter — лёгкий джиттер опроса, чтобы два сервера Shards не били узлы синхронно.
var randJitter = rand.Int63n
