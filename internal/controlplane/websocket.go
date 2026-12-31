package controlplane

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"ota-platform/internal/cluster"
)

const (
	writeWait      = 10 * time.Second
	pongWait       = 60 * time.Second
	pingPeriod     = (pongWait * 9) / 10
	maxMessageSize = 4096
	// maxTopicsPerClient bounds the topic set one connection can build up.
	maxTopicsPerClient = 64
)

// WSEvent represents an event broadcast to WebSocket clients.
type WSEvent struct {
	Type       string      `json:"type"` // "card_status", "campaign_status", "campaign_completed"
	CampaignID string      `json:"campaign_id,omitempty"`
	CardID     string      `json:"card_id,omitempty"`
	Data       interface{} `json:"data"`
}

// WSHub manages WebSocket connections and broadcasts.
type WSHub struct {
	clients    map[*WSClient]bool
	broadcast  chan *WSEvent
	register   chan *WSClient
	unregister chan *WSClient
	mu         sync.RWMutex
	logger     *zap.Logger

	// The other engines (see share).
	peers     *cluster.Peers
	out       chan *WSEvent
	listeners map[string]time.Time // URLs of engines with consoles, until when
	joined    chan struct{}
}

// WSClient represents a single WebSocket connection.
type WSClient struct {
	hub  *WSHub
	conn *websocket.Conn
	send chan []byte

	// topics is written by the client's read loop and read by every
	// broadcaster, so it is only touched under mu.
	mu     sync.Mutex
	topics map[string]struct{}
}

// subscribe adds a topic. It returns false when the client already holds
// maxTopicsPerClient topics.
func (c *WSClient) subscribe(topic string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.topics[topic]; ok {
		return true
	}
	if len(c.topics) >= maxTopicsPerClient {
		return false
	}
	c.topics[topic] = struct{}{}
	return true
}

func (c *WSClient) unsubscribe(topic string) {
	c.mu.Lock()
	delete(c.topics, topic)
	c.mu.Unlock()
}

// wantsCampaign reports whether the client gets events of a campaign: a client
// without subscriptions gets everything.
func (c *WSClient) wantsCampaign(campaignID string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.topics) == 0 {
		return true
	}
	_, ok := c.topics["campaign:"+campaignID]
	return ok
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	// Same-origin (the console served by the engine) or one of ALLOWED_ORIGINS.
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		if u, err := url.Parse(origin); err == nil && u.Host == r.Host {
			return true
		}
		return slices.Contains(allowedOrigins(), origin)
	},
}

// NewWSHub creates a new WebSocket hub.
func NewWSHub(logger *zap.Logger) *WSHub {
	return &WSHub{
		clients:    make(map[*WSClient]bool),
		broadcast:  make(chan *WSEvent, 256),
		register:   make(chan *WSClient),
		unregister: make(chan *WSClient),
		joined:     make(chan struct{}, 1),
		logger:     logger,
	}
}

// Run starts the hub's event loop (run as goroutine).
func (h *WSHub) Run(ctx context.Context) {
	for {
		select {
		case client := <-h.register:
			h.mu.Lock()
			h.clients[client] = true
			h.mu.Unlock()
			select {
			case h.joined <- struct{}{}:
			default:
			}
			h.logger.Debug("websocket client connected",
				zap.Int("total_clients", len(h.clients)),
			)

		case client := <-h.unregister:
			h.mu.Lock()
			if _, ok := h.clients[client]; ok {
				delete(h.clients, client)
				close(client.send)
			}
			h.mu.Unlock()
			h.logger.Debug("websocket client disconnected",
				zap.Int("total_clients", len(h.clients)),
			)

		case event := <-h.broadcast:
			data, err := json.Marshal(event)
			if err != nil {
				h.logger.Error("failed to marshal websocket event", zap.Error(err))
				continue
			}
			h.mu.RLock()
			for client := range h.clients {
				select {
				case client.send <- data:
				default:
					// Client buffer full; disconnect it.
					go func(c *WSClient) {
						h.unregister <- c
					}(client)
				}
			}
			h.mu.RUnlock()

		case <-ctx.Done():
			return
		}
	}
}

// Broadcast sends an event to all connected clients, also of other engines.
func (h *WSHub) Broadcast(event *WSEvent) {
	h.passOn(event)
	h.toAll(event)
}

// show sends an event of another engine to this one's clients.
func (h *WSHub) show(event *WSEvent) {
	if event.CardID != "" {
		h.toCampaign(event.CampaignID, event)
	} else {
		h.toAll(event)
	}
}

func (h *WSHub) toAll(event *WSEvent) {
	select {
	case h.broadcast <- event:
	default:
		h.logger.Warn("websocket broadcast channel full, dropping event",
			zap.String("type", event.Type),
		)
	}
}

// BroadcastToCampaign sends an event about a card to the clients watching its
// campaign, also of other engines.
func (h *WSHub) BroadcastToCampaign(campaignID string, event *WSEvent) {
	h.passOn(event)
	h.toCampaign(campaignID, event)
}

func (h *WSHub) toCampaign(campaignID string, event *WSEvent) {
	data, err := json.Marshal(event)
	if err != nil {
		h.logger.Error("failed to marshal websocket event", zap.Error(err))
		return
	}

	h.mu.RLock()
	defer h.mu.RUnlock()

	for client := range h.clients {
		if client.wantsCampaign(campaignID) {
			select {
			case client.send <- data:
			default:
				go func(c *WSClient) {
					h.unregister <- c
				}(client)
			}
		}
	}
}

// HandleWebSocket is the HTTP handler for upgrading to WebSocket.
func (h *WSHub) HandleWebSocket(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		h.logger.Error("websocket upgrade failed", zap.Error(err))
		return
	}

	client := &WSClient{
		hub:    h,
		conn:   conn,
		send:   make(chan []byte, 256),
		topics: make(map[string]struct{}),
	}

	h.register <- client

	go client.writePump()
	go client.readPump()
}

// subscribeMessage is the JSON structure clients send to subscribe to topics.
type subscribeMessage struct {
	Action string `json:"action"` // "subscribe" or "unsubscribe"
	Topic  string `json:"topic"`  // e.g., "campaign:<uuid>"
}

// readPump pumps messages from the WebSocket connection to the hub.
func (c *WSClient) readPump() {
	defer func() {
		c.hub.unregister <- c
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(maxMessageSize)
	if err := c.conn.SetReadDeadline(time.Now().Add(pongWait)); err != nil {
		return
	}
	c.conn.SetPongHandler(func(string) error {
		return c.conn.SetReadDeadline(time.Now().Add(pongWait))
	})

	for {
		_, message, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseNormalClosure) {
				c.hub.logger.Warn("websocket read error", zap.Error(err))
			}
			return
		}

		var msg subscribeMessage
		if err := json.Unmarshal(message, &msg); err != nil {
			c.hub.logger.Debug("ignoring invalid websocket message from client", zap.Error(err))
			continue
		}

		switch msg.Action {
		case "subscribe":
			if msg.Topic == "" {
				continue
			}
			if !c.subscribe(msg.Topic) {
				c.hub.logger.Debug("websocket client topic limit reached", zap.String("topic", msg.Topic))
				continue
			}
			c.hub.logger.Debug("client subscribed to topic", zap.String("topic", msg.Topic))
		case "unsubscribe":
			c.unsubscribe(msg.Topic)
			c.hub.logger.Debug("client unsubscribed from topic", zap.String("topic", msg.Topic))
		}
	}
}

// writePump pumps messages from the hub to the WebSocket connection.
func (c *WSClient) writePump() {
	ticker := time.NewTicker(pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			if err := c.conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
				return
			}
			if !ok {
				// Hub closed the channel.
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			w, err := c.conn.NextWriter(websocket.TextMessage)
			if err != nil {
				return
			}
			if _, err := w.Write(message); err != nil {
				return
			}

			// Drain any queued messages into the same write.
			n := len(c.send)
			for i := 0; i < n; i++ {
				if _, err := w.Write([]byte("\n")); err != nil {
					return
				}
				if _, err := w.Write(<-c.send); err != nil {
					return
				}
			}

			if err := w.Close(); err != nil {
				return
			}

		case <-ticker.C:
			if err := c.conn.SetWriteDeadline(time.Now().Add(writeWait)); err != nil {
				return
			}
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
