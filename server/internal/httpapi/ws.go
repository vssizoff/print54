package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"

	"printsystem/contracts"
	"printsystem/server/internal/apperr"
)

type wsMessage struct {
	Type      string         `json:"type"`
	EventID   int64          `json:"event_id,omitempty"`
	JobID     string         `json:"job_id,omitempty"`
	CreatedAt *time.Time     `json:"created_at,omitempty"`
	Payload   map[string]any `json:"payload,omitempty"`
}

type wsClient struct {
	pcID string
	send chan []byte
}

// Hub tracks authenticated PC WebSocket connections. WebSocket is only a
// low-latency hint; REST sync remains the source of truth.
type Hub struct {
	mu      sync.RWMutex
	clients map[string]map[*wsClient]struct{}
}

func NewHub() *Hub {
	return &Hub{clients: map[string]map[*wsClient]struct{}{}}
}

func (h *Hub) register(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients[c.pcID] == nil {
		h.clients[c.pcID] = map[*wsClient]struct{}{}
	}
	h.clients[c.pcID][c] = struct{}{}
}

func (h *Hub) unregister(c *wsClient) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if set := h.clients[c.pcID]; set != nil {
		delete(set, c)
		if len(set) == 0 {
			delete(h.clients, c.pcID)
		}
	}
}

// Publish sends a lightweight event notification to all connections of pcID.
func (h *Hub) Publish(pcID string, evt contracts.DeviceEvent) {
	if h == nil {
		return
	}
	created := evt.CreatedAt
	msg, err := json.Marshal(wsMessage{
		Type: evt.Type, EventID: evt.ID, JobID: evt.JobID, CreatedAt: &created, Payload: evt.Payload,
	})
	if err != nil {
		return
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	for c := range h.clients[pcID] {
		select {
		case c.send <- msg:
		default:
			// Slow consumer: drop hint. Client recovers through REST sync.
		}
	}
}

func (h *Hub) OnlineCount(pcID string) int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients[pcID])
}

func (s *Server) handleDeviceWS(w http.ResponseWriter, r *http.Request) {
	pcID := pcIDFrom(r)
	// Device credentials are carried in headers, not cookies/URL, so origin
	// checks are not needed for CSRF protection here.
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(64 << 10)
	client := &wsClient{pcID: pcID, send: make(chan []byte, 64)}
	if s.hub != nil {
		s.hub.register(client)
		defer s.hub.unregister(client)
	}
	hello, _ := json.Marshal(map[string]any{"type": "connected", "server_time": s.jobs.Now()})
	client.send <- hello

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	// Reader: detects disconnects and ignores client payloads.
	go func() {
		defer cancel()
		for {
			if _, _, err := conn.Read(ctx); err != nil {
				return
			}
		}
	}()
	ping := time.NewTicker(20 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case msg := <-client.send:
			wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Write(wctx, websocket.MessageText, msg)
			wcancel()
			if err != nil {
				return
			}
		case <-ping.C:
			pctx, pcancel := context.WithTimeout(ctx, 10*time.Second)
			err := conn.Ping(pctx)
			pcancel()
			if err != nil {
				return
			}
		}
	}
}

var _ = apperr.CodeUnauthorized
