package ws

import (
        "encoding/json"
        "errors"
        "net/http"
        "net/http/httptest"
        "strings"
        "testing"
        "time"

        "github.com/gorilla/websocket"
)

func TestHubAuthAndEvents(t *testing.T) {
        hub := NewHub(func(token string) (string, error) {
                if !strings.HasPrefix(token, "ok.") {
                        return "", errUnauthorized
                }
                return "user-1", nil
        })
        srv := httptest.NewServer(http.HandlerFunc(hub.HandleWS))
        defer srv.Close()

        // Без JWT — отказ (ТЗ 3.6).
        resp, err := http.Get("http" + strings.TrimPrefix(srv.URL, "http") + "/ws")
        if err != nil {
                t.Fatal(err)
        }
        resp.Body.Close()
        if resp.StatusCode != http.StatusUnauthorized {
                t.Fatalf("handshake без JWT: %d", resp.StatusCode)
        }

        // С JWT — апгрейд и получение события balance:update.
        url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?token=ok.token"
        c, _, err := websocket.DefaultDialer.Dial(url, nil)
        if err != nil {
                t.Fatalf("dial: %v", err)
        }
        defer c.Close()

        go func() {
                time.Sleep(50 * time.Millisecond)
                hub.PublishBalanceUpdate("user-1", 1_000_000)
        }()
        _ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
        _, msg, err := c.ReadMessage()
        if err != nil {
                t.Fatalf("read: %v", err)
        }
        var ev Event
        if err := json.Unmarshal(msg, &ev); err != nil {
                t.Fatal(err)
        }
        if ev.Type != "balance:update" || ev.Payload["balance"].(float64) != 1_000_000 {
                t.Fatalf("событие: %v", ev)
        }
}

func TestHubRateLimit(t *testing.T) {
        hub := NewHub(func(token string) (string, error) { return "user-2", nil })
        srv := httptest.NewServer(http.HandlerFunc(hub.HandleWS))
        defer srv.Close()
        url := "ws" + strings.TrimPrefix(srv.URL, "http") + "/ws?token=x"
        c, _, err := websocket.DefaultDialer.Dial(url, nil)
        if err != nil {
                t.Fatal(err)
        }
        defer c.Close()
        // 11 сообщений за секунду → соединение закрывается 1008 (ТЗ 3.6).
        for i := 0; i < 11; i++ {
                _ = c.WriteMessage(websocket.TextMessage, []byte("x"))
                time.Sleep(5 * time.Millisecond)
        }
        _ = c.SetReadDeadline(time.Now().Add(2 * time.Second))
        _, _, err = c.ReadMessage() // сервер шлёт close-frame
        if err == nil {
                t.Fatal("rate limit не закрыл соединение")
        }
}

var errUnauthorized = errors.New("bad token")
