// Package ws provides a pure in-process WebSocket hub for admin updates.
package ws

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"github.com/coder/websocket"
)

const (
	clientSendBuffer = 64
	writeTimeout     = 5 * time.Second
)

// Hub manages active admin WebSocket connections.
type Hub struct {
	mu      sync.RWMutex
	clients map[*Client]struct{}
}

// Client is one accepted WebSocket connection owned by a Hub.
type Client struct {
	hub        *Hub
	conn       *websocket.Conn
	send       chan []byte
	done       chan struct{}
	writerDone chan struct{}
	closeOnce  sync.Once
}

// NewHub returns an empty Hub. The zero value is also ready for use.
func NewHub() *Hub {
	return &Hub{clients: make(map[*Client]struct{})}
}

func (h *Hub) addClient(c *Client) {
	h.mu.Lock()
	if h.clients == nil {
		h.clients = make(map[*Client]struct{})
	}
	h.clients[c] = struct{}{}
	h.mu.Unlock()
}

func (h *Hub) removeClient(c *Client) bool {
	h.mu.Lock()
	_, existed := h.clients[c]
	if existed {
		delete(h.clients, c)
	}
	h.mu.Unlock()
	return existed
}

// Accept upgrades the HTTP request to a WebSocket and registers the client.
// Origin verification is disabled here because callers authenticate first and
// admin consoles may connect cross-origin through a dev proxy or reverse proxy.
func (h *Hub) Accept(w http.ResponseWriter, r *http.Request) (*Client, error) {
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return nil, err
	}

	client := &Client{
		hub:        h,
		conn:       conn,
		send:       make(chan []byte, clientSendBuffer),
		done:       make(chan struct{}),
		writerDone: make(chan struct{}),
	}
	h.addClient(client)
	go client.writeLoop()
	return client, nil
}

func (c *Client) writeLoop() {
	defer close(c.writerDone)
	for {
		select {
		case <-c.done:
			return
		case payload := <-c.send:
			select {
			case <-c.done:
				return
			default:
			}

			ctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
			err := c.conn.Write(ctx, websocket.MessageText, payload)
			cancel()
			if err != nil {
				log.Printf("WebSocket write failed: %v", err)
				c.hub.removeClient(c)
				c.shutdown(websocket.StatusInternalError, "write failed", false)
				return
			}
		}
	}
}

// shutdown closes the client exactly once. Graceful shutdown sends a close
// frame asynchronously so a dead peer cannot block the caller; non-graceful
// shutdown closes the connection immediately.
func (c *Client) shutdown(code websocket.StatusCode, reason string, graceful bool) {
	c.closeOnce.Do(func() {
		close(c.done)
		closeFn := func() {
			if c.conn == nil {
				return
			}
			if graceful {
				_ = c.conn.Close(code, reason)
			} else {
				_ = c.conn.CloseNow()
			}
		}
		if graceful {
			go closeFn()
		} else {
			closeFn()
		}
	})
}

// RunClient reads frames until the connection closes or ctx is done, then
// unregisters and closes the client cleanly.
func (h *Hub) RunClient(ctx context.Context, c *Client) {
	if c == nil {
		return
	}
	defer func() {
		h.removeClient(c)
		c.shutdown(websocket.StatusNormalClosure, "", false)
		if c.writerDone != nil {
			<-c.writerDone
		}
	}()

	for {
		if _, _, err := c.conn.Read(ctx); err != nil {
			return
		}
	}
}

// Publish JSON-marshals message once and fans it out non-blockingly to every
// connected client. Slow clients are evicted rather than blocking the caller.
func (h *Hub) Publish(message any) {
	payload, err := json.Marshal(message)
	if err != nil {
		log.Printf("WebSocket publish marshal error: %v", err)
		return
	}

	h.mu.RLock()
	var slow []*Client
	for client := range h.clients {
		select {
		case client.send <- payload:
		default:
			slow = append(slow, client)
		}
	}
	h.mu.RUnlock()

	for _, client := range slow {
		if h.removeClient(client) {
			log.Printf("Evicting slow WebSocket client")
			go client.shutdown(websocket.StatusPolicyViolation, "slow consumer", false)
		}
	}
}

// Count returns the number of active connections.
func (h *Hub) Count() int {
	h.mu.RLock()
	count := len(h.clients)
	h.mu.RUnlock()
	return count
}

// CloseAll gracefully shuts down all connected clients.
func (h *Hub) CloseAll() {
	h.mu.Lock()
	clients := make([]*Client, 0, len(h.clients))
	for client := range h.clients {
		clients = append(clients, client)
		delete(h.clients, client)
	}
	h.mu.Unlock()

	for _, client := range clients {
		client.shutdown(websocket.StatusGoingAway, "server shutting down", true)
	}
}
