package gateway

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The read loop, heartbeat and reconnect of a connection the Gateway closed leave the connection it opened next alone.
// Each test holds the old connection's work at a log line, standing in for the scheduler, while Close and Open run

// blockOnLog holds the nth log of message until release is closed, closing blocked once it holds
type blockOnLog struct {
	message string
	nth     int32
	count   *atomic.Int32
	once    *sync.Once
	blocked chan struct{}
	release chan struct{}
}

func newBlockOnLog(message string, nth int32) blockOnLog {
	return blockOnLog{message: message, nth: nth, count: new(atomic.Int32), once: new(sync.Once), blocked: make(chan struct{}), release: make(chan struct{})}
}

func (h blockOnLog) Enabled(context.Context, slog.Level) bool { return true }
func (h blockOnLog) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h blockOnLog) WithGroup(string) slog.Handler            { return h }
func (h blockOnLog) Handle(_ context.Context, record slog.Record) error {
	if record.Message == h.message && h.count.Add(1) == h.nth {
		h.once.Do(func() { close(h.blocked) })
		<-h.release
	}
	return nil
}

// await waits for the held log
func (h blockOnLog) await(t *testing.T) {
	t.Helper()
	select {
	case <-h.blocked:
	case <-time.After(5 * time.Second):
		t.Fatalf("no %q", h.message)
	}
}

// reopen closes the Gateway and opens it again
func reopen(t *testing.T, g Gateway) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.Close(ctx)
	if err := g.Open(ctx); err != nil {
		t.Fatalf("reopen: %v", err)
	}
}

// A reconnect the dropped connection began, held before it connects while the Gateway is closed and opened again,
// finds the new connection and ends without reporting it as a failure
func TestReplacedConnectionReconnectSilent(t *testing.T) {
	t.Parallel()

	// 1: the first Open, 2: the reconnect after the drop
	held := newBlockOnLog("opening gateway connection", 2)
	reported := make(chan error, 4)
	g := newTestGateway(t, func(n int, c *testConn) {
		if n == 0 {
			// drop the connection once READY is sent, as a network failure would
			c.serve(time.Minute, func() { _ = c.conn.UnderlyingConn().Close() })
			return
		}
		c.serve(time.Minute, nil)
	}, WithLogger(slog.New(held)), WithCloseHandler(func(_ Gateway, err error, _ bool) { reported <- err }))
	openTestGateway(t, g)

	held.await(t)
	reopen(t, g)
	close(held.release)

	select {
	case err := <-reported:
		t.Fatalf("the reconnect from before Close reported: %v", err)
	case <-time.After(time.Second):
	}
}

// The read loop of the dropped connection, held between its check and closing it, doesn't close the new connection
func TestReplacedConnectionReadLoopLeavesNew(t *testing.T) {
	t.Parallel()

	held := newBlockOnLog("gateway close received", 1)
	closed := make(chan int, 4)
	g := newTestGateway(t, func(n int, c *testConn) {
		if n == 0 {
			c.serve(time.Minute, func() { _ = c.conn.UnderlyingConn().Close() })
			return
		}
		c.conn.SetCloseHandler(func(code int, _ string) error {
			closed <- code
			return nil
		})
		c.serve(time.Minute, nil)
	}, WithLogger(slog.New(held)))
	openTestGateway(t, g)

	held.await(t)
	reopen(t, g)
	close(held.release)

	select {
	case code := <-closed:
		t.Fatalf("the old read loop closed the new connection with %d", code)
	case <-time.After(time.Second):
	}
	if status := g.Status(); status != StatusReady {
		t.Fatalf("status: %s, want Ready", status)
	}
}

// The read loop of a connection closed while it identifies doesn't send its IDENTIFY on the new connection, nor set
// the new one's status
func TestReplacedConnectionIdentifyLeavesNew(t *testing.T) {
	t.Parallel()

	held := newBlockOnLog("sending Identify command", 1)
	identifies := make(chan int, 8)
	g := newTestGateway(t, func(n int, c *testConn) {
		if err := c.write(OpcodeHello, 0, "", `{"heartbeat_interval":60000}`); err != nil {
			return
		}
		ready := false
		for {
			frame, err := c.read()
			if err != nil {
				return
			}
			if frame.Op != OpcodeIdentify {
				continue
			}
			identifies <- n
			if !ready {
				ready = true
				_ = c.write(OpcodeDispatch, 1, EventTypeReady, `{"v":10,"session_id":"session"}`)
			}
		}
	}, WithLogger(slog.New(held)))

	firstOpen := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		firstOpen <- g.Open(ctx)
	}()
	held.await(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.Close(ctx)
	<-firstOpen
	openTestGateway(t, g)
	close(held.release)

	time.Sleep(500 * time.Millisecond)
	count := map[int]int{}
	for len(identifies) > 0 {
		count[<-identifies]++
	}
	if count[1] != 1 {
		t.Errorf("the new connection got %d IDENTIFYs, want 1", count[1])
	}
	if status := g.Status(); status != StatusReady {
		t.Errorf("status: %s, want Ready", status)
	}
	if err := g.Send(ctx, OpcodePresenceUpdate, MessageDataPresenceUpdate{}); err != nil {
		t.Errorf("send: %v", err)
	}
}
