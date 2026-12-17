package wsmanager

import (
	"context"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// KeepAlive tracks one physical connection. Data writes are serialized by
// the relay; control frames never enter its message or accounting pipeline.
type KeepAlive struct {
	mu      sync.Mutex
	last    time.Time
	writing bool
	cancel  context.CancelFunc
	done    chan struct{}
}

// StartKeepAlive must run before the first read. The existing reader handles
// control frames, including Gorilla's automatic Pong reply.
func StartKeepAlive(parent context.Context, conn *websocket.Conn, interval time.Duration) *KeepAlive {
	if interval <= 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(parent)
	k := &KeepAlive{last: time.Now(), cancel: cancel, done: make(chan struct{})}
	ping, pong := conn.PingHandler(), conn.PongHandler()
	conn.SetPingHandler(func(data string) error {
		k.Activity()
		return ping(data)
	})
	conn.SetPongHandler(func(data string) error {
		k.Activity()
		return pong(data)
	})
	go k.run(ctx, conn, interval)
	return k
}

func (k *KeepAlive) Stop() {
	if k != nil {
		k.cancel()
		<-k.done
	}
}

func (k *KeepAlive) Activity() {
	if k != nil {
		k.mu.Lock()
		k.last = time.Now()
		k.mu.Unlock()
	}
}

// WriteMessage keeps a slow data write from being mistaken for an idle
// connection. In particular, a Ping must not cut short the stream write budget.
func (k *KeepAlive) WriteMessage(conn *websocket.Conn, kind int, data []byte) error {
	if k == nil {
		return conn.WriteMessage(kind, data)
	}
	k.mu.Lock()
	k.writing = true
	k.mu.Unlock()
	err := conn.WriteMessage(kind, data)
	k.mu.Lock()
	k.writing = false
	if err != nil {
		k.cancel()
	} else {
		k.last = time.Now()
	}
	k.mu.Unlock()
	return err
}

func (k *KeepAlive) run(ctx context.Context, conn *websocket.Conn, interval time.Duration) {
	defer close(k.done)
	defer k.cancel()
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			delay, err := k.pingIfIdle(ctx, conn, interval)
			if err != nil {
				// Unblock ReadMessage so the owner uses its normal close path.
				_ = conn.Close()
				return
			}
			timer.Reset(delay)
		}
	}
}

func (k *KeepAlive) pingIfIdle(ctx context.Context, conn *websocket.Conn, interval time.Duration) (time.Duration, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if ctx.Err() != nil || k.writing {
		return interval, nil
	}
	if remaining := interval - time.Since(k.last); remaining > 0 {
		return remaining, nil
	}
	err := conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
	k.last = time.Now()
	return interval, err
}
