package ws

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func waitFor(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before timeout")
}

func dialWS(t *testing.T, url string) *websocket.Conn {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, url, &websocket.DialOptions{
		HTTPHeader: http.Header{"Origin": []string{"http://cross-origin.example"}},
	})
	if err != nil {
		t.Fatalf("dial failed: %v", err)
	}
	return conn
}

func TestHubPublishCountAndClose(t *testing.T) {
	hub := NewHub()
	runCtx, cancelRun := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, err := hub.Accept(w, r)
		if err != nil {
			return
		}
		hub.RunClient(runCtx, client)
	}))
	t.Cleanup(func() {
		hub.CloseAll()
		cancelRun()
		server.Close()
	})

	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")
	c1 := dialWS(t, wsURL)
	defer c1.CloseNow()
	c2 := dialWS(t, wsURL)
	defer c2.CloseNow()

	waitFor(t, 2*time.Second, func() bool { return hub.Count() == 2 })

	hub.Publish(map[string]any{"type": "message", "session_id": "sess_1"})
	readJSON := func(conn *websocket.Conn) map[string]any {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, data, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(data, &decoded); err != nil {
			t.Fatalf("invalid json %q: %v", data, err)
		}
		return decoded
	}
	for i, conn := range []*websocket.Conn{c1, c2} {
		got := readJSON(conn)
		if got["type"] != "message" || got["session_id"] != "sess_1" {
			t.Fatalf("client %d got %#v", i, got)
		}
	}

	// Unserializable messages are dropped without affecting connected clients.
	hub.Publish(func() {})
	if hub.Count() != 2 {
		t.Fatalf("invalid publish changed count: %d", hub.Count())
	}

	if err := c1.Close(websocket.StatusNormalClosure, "done"); err != nil {
		t.Fatalf("client close: %v", err)
	}
	waitFor(t, 2*time.Second, func() bool { return hub.Count() == 1 })

	hub.CloseAll()
	if hub.Count() != 0 {
		t.Fatalf("Count after CloseAll = %d", hub.Count())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, _, err := c2.Read(ctx); err == nil {
		t.Fatal("client should be closed after CloseAll")
	}
}

func TestHubConcurrentPublishConnect(t *testing.T) {
	hub := NewHub()
	runCtx, cancelRun := context.WithCancel(context.Background())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		client, err := hub.Accept(w, r)
		if err != nil {
			return
		}
		hub.RunClient(runCtx, client)
	}))
	t.Cleanup(func() {
		hub.CloseAll()
		cancelRun()
		server.Close()
	})
	wsURL := "ws" + strings.TrimPrefix(server.URL, "http")

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn := dialWS(t, wsURL)
			defer conn.CloseNow()
			waitFor(t, 2*time.Second, func() bool { return hub.Count() > 0 })
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			_, _, _ = conn.Read(ctx)
			cancel()
		}()
	}
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			hub.Publish(map[string]int{"n": i})
		}(i)
	}
	wg.Wait()
	waitFor(t, 2*time.Second, func() bool { return hub.Count() == 0 })
}

func TestHubEvictsSlowClientWithoutBlocking(t *testing.T) {
	hub := NewHub()
	client := &Client{
		hub:        hub,
		send:       make(chan []byte, 1),
		done:       make(chan struct{}),
		writerDone: make(chan struct{}),
	}
	client.send <- []byte("already full")
	hub.addClient(client)

	start := time.Now()
	hub.Publish(map[string]string{"type": "update"})
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Publish blocked for %s", elapsed)
	}
	if hub.Count() != 0 {
		t.Fatalf("slow client was not evicted: count=%d", hub.Count())
	}
}

func TestZeroValueHub(t *testing.T) {
	var hub Hub
	if hub.Count() != 0 {
		t.Fatal("zero-value hub should be empty")
	}
	hub.Publish(map[string]string{"type": "noop"})
	hub.CloseAll()
}
