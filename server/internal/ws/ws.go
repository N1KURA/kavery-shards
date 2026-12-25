// Package ws — WebSocket-хаб MVP-1 (ТЗ v1.1, раздел 3.6):
// WSS /ws, JWT в handshake, события spawn:new / spawn:expired /
// spawn:claimed / balance:update / batch:included, лимит 10 сообщений/с.
package ws

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"shards/internal/model"
)

// Event — формат события сервера (ТЗ 3.6).
type Event struct {
	Type    string         `json:"type"` // spawn:new | spawn:expired | spawn:claimed | balance:update | batch:included
	Payload map[string]any `json:"payload"`
	At      int64          `json:"at"` // мс
}

// AuthFunc — проверка access-токена в handshake → userID.
type AuthFunc func(token string) (string, error)

// Hub — реестр соединений по userID.
type Hub struct {
	mu      sync.RWMutex
	clients map[string]map[*conn]struct{}
	upgr    websocket.Upgrader
	auth    AuthFunc
}

type conn struct {
	c      *websocket.Conn
	mu     sync.Mutex // сериализация записи в одно соединение
	sent   time.Time
	rateN  int
	closed bool
}

// NewHub.
func NewHub(auth AuthFunc) *Hub {
	return &Hub{
		clients: map[string]map[*conn]struct{}{},
		upgr: websocket.Upgrader{
			ReadBufferSize:  1024,
			WriteBufferSize: 4096,
			CheckOrigin: func(r *http.Request) bool {
				// Мобильный клиент Flutter и origin проверяет по JWT;
				// CORS для WS-апгрейда не применяется (не cookies).
				return true
			},
		},
		auth: auth,
	}
}

// HandleWS — GET /ws?token=… (JWT в handshake, ТЗ 3.6).
func (h *Hub) HandleWS(w http.ResponseWriter, r *http.Request) {
	token := r.URL.Query().Get("token")
	if token == "" {
		// Также принимаем Authorization: Bearer … (запасной канал).
		hdr := r.Header.Get("Authorization")
		token = strings.TrimPrefix(hdr, "Bearer ")
	}
	userID, err := h.auth(token)
	if err != nil {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	c, err := h.upgr.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	k := &conn{c: c, sent: time.Now()}
	h.mu.Lock()
	if h.clients[userID] == nil {
		h.clients[userID] = map[*conn]struct{}{}
	}
	h.clients[userID][k] = struct{}{}
	h.mu.Unlock()

	// Читающий цикл: только контроль (ping/pong/close) — MVP-1 не ждёт
	// данных от клиента, rate limit 10 сообщений/с (ТЗ 3.6).
	go h.readLoop(userID, k)
}

func (h *Hub) readLoop(userID string, k *conn) {
	defer h.drop(userID, k)
	k.c.SetReadLimit(4096)
	for {
		_, _, err := k.c.ReadMessage()
		if err != nil {
			return
		}
		k.mu.Lock()
		now := time.Now()
		if now.Sub(k.sent) >= time.Second {
			k.sent = now
			k.rateN = 0
		}
		k.rateN++
		over := k.rateN > 10
		k.mu.Unlock()
		if over {
			// Превышен лимит — соединение закрывается (ТЗ 3.6).
			k.mu.Lock()
			if !k.closed {
				_ = k.c.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(1008, "rate limit"),
					time.Now().Add(time.Second))
				k.closed = true
			}
			k.mu.Unlock()
			return
		}
	}
}

func (h *Hub) drop(userID string, k *conn) {
	k.mu.Lock()
	k.closed = true
	k.mu.Unlock()
	_ = k.c.Close()
	h.mu.Lock()
	if m, ok := h.clients[userID]; ok {
		delete(m, k)
		if len(m) == 0 {
			delete(h.clients, userID)
		}
	}
	h.mu.Unlock()
}

// sendUser — точечная доставка игроку.
func (h *Hub) sendUser(userID string, ev Event) {
	if h == nil {
		return
	}
	ev.At = time.Now().UnixMilli()
	data, err := json.Marshal(ev)
	if err != nil {
		return
	}
	h.mu.RLock()
	conns := make([]*conn, 0, len(h.clients[userID]))
	for k := range h.clients[userID] {
		conns = append(conns, k)
	}
	h.mu.RUnlock()
	for _, k := range conns {
		k.mu.Lock()
		if !k.closed {
			_ = k.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if err := k.c.WriteMessage(websocket.TextMessage, data); err != nil {
				k.closed = true
			}
		}
		k.mu.Unlock()
	}
}

// PublishBalanceUpdate — balance:update (ТЗ 3.2).
func (h *Hub) PublishBalanceUpdate(userID string, balance int64) {
	h.sendUser(userID, Event{Type: "balance:update", Payload: map[string]any{"balance": balance}})
}

// PublishSpawnNew — spawn:new: осколок в радиусе (радар подписчика).
func (h *Hub) PublishSpawnNew(userID string, sp *model.Spawn, distM float64) {
	h.sendUser(userID, Event{Type: "spawn:new", Payload: map[string]any{
		"spawn_id": sp.ID, "point": sp.Point, "distance_m": distM,
		"expires_at": sp.ExpiresAt.UnixMilli(), "ttl_s": int(time.Until(sp.ExpiresAt).Seconds()),
	}})
}

// PublishSpawnClaimed — spawn:claimed (обезличенно, ТЗ 3.6).
func (h *Hub) PublishSpawnClaimed(spawnID string) {
	// Анонс всем подключённым — событие не содержит userID.
	h.mu.RLock()
	users := make([]string, 0, len(h.clients))
	for u := range h.clients {
		users = append(users, u)
	}
	h.mu.RUnlock()
	for _, u := range users {
		h.sendUser(u, Event{Type: "spawn:claimed", Payload: map[string]any{"spawn_id": spawnID}})
	}
}

// PublishBatchIncluded — batch:included (батч попал в блок Kavery).
func (h *Hub) PublishBatchIncluded(batchID int64, blockHeight uint64) {
	h.mu.RLock()
	users := make([]string, 0, len(h.clients))
	for u := range h.clients {
		users = append(users, u)
	}
	h.mu.RUnlock()
	for _, u := range users {
		h.sendUser(u, Event{Type: "batch:included", Payload: map[string]any{
			"batch_id": batchID, "block_height": blockHeight,
		}})
	}
}
