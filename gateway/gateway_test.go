package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/klauspost/compress/zlib"
	"github.com/klauspost/compress/zstd"

	"github.com/disgoorg/disgo/discord"
)

// testFrame is a frame as the fake gateway reads and writes it
type testFrame struct {
	Op Opcode          `json:"op"`
	S  int             `json:"s,omitempty"`
	T  EventType       `json:"t,omitempty"`
	D  json.RawMessage `json:"d,omitempty"`
}

// testConn is one connection to the fake gateway
type testConn struct {
	t    *testing.T
	conn *websocket.Conn
	mu   sync.Mutex

	// compress, if not nil, compresses a frame as the next part of the connection's stream
	compress func(frame []byte) []byte
}

func (c *testConn) write(op Opcode, s int, t EventType, d string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	frame := testFrame{Op: op, S: s, T: t}
	if d != "" {
		frame.D = json.RawMessage(d)
	}
	data, err := json.Marshal(frame)
	if err != nil {
		return err
	}
	if c.compress != nil {
		return c.conn.WriteMessage(websocket.BinaryMessage, c.compress(data))
	}
	return c.conn.WriteMessage(websocket.TextMessage, data)
}

// streamCompressor compresses frames as Discord's zlib-stream and zstd-stream do: one stream for the connection,
// flushed after every frame
func streamCompressor(t testing.TB, compression CompressionType) func(frame []byte) []byte {
	var (
		buf bytes.Buffer
		w   interface {
			io.Writer
			Flush() error
		}
	)
	switch compression {
	case CompressionZlibStream:
		w = zlib.NewWriter(&buf)
	case CompressionZstdStream:
		enc, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		w = enc
	default:
		return nil
	}
	return func(frame []byte) []byte {
		buf.Reset()
		if _, err := w.Write(frame); err != nil {
			t.Error(err)
		}
		if err := w.Flush(); err != nil {
			t.Error(err)
		}
		return bytes.Clone(buf.Bytes())
	}
}

func (c *testConn) read() (testFrame, error) {
	var frame testFrame
	err := c.conn.ReadJSON(&frame)
	return frame, err
}

// serve plays Discord: HELLO, then READY on IDENTIFY, RESUMED on RESUME and an ACK on every HEARTBEAT.
// ready, if not nil, runs after READY
func (c *testConn) serve(heartbeatInterval time.Duration, ready func()) {
	if err := c.write(OpcodeHello, 0, "", `{"heartbeat_interval":`+strconv.Itoa(int(heartbeatInterval/time.Millisecond))+`}`); err != nil {
		return
	}
	for {
		frame, err := c.read()
		if err != nil {
			return
		}
		switch frame.Op {
		case OpcodeIdentify:
			err = c.write(OpcodeDispatch, 1, EventTypeReady, `{"v":10,"session_id":"session","resume_gateway_url":"`+c.conn.LocalAddr().String()+`"}`)
			if err == nil && ready != nil {
				ready()
			}
		case OpcodeResume:
			err = c.write(OpcodeDispatch, 0, EventTypeResumed, `{}`)
		case OpcodeHeartbeat:
			err = c.write(OpcodeHeartbeatACK, 0, "", "")
		}
		if err != nil {
			return
		}
	}
}

// newTestGateway starts a fake gateway that hands each connection to handle, and a Gateway that dials it
func newTestGateway(t *testing.T, handle func(n int, c *testConn), opts ...ConfigOpt) Gateway {
	t.Helper()
	return newTestGatewayWithHandler(t, handle, func(Gateway, EventType, int, EventData) {}, opts...)
}

// newTestGatewayWithHandler is newTestGateway, with the Gateway's events going to eventHandler
func newTestGatewayWithHandler(t *testing.T, handle func(n int, c *testConn), eventHandler EventHandlerFunc, opts ...ConfigOpt) Gateway {
	t.Helper()

	var (
		upgrader websocket.Upgrader
		mu       sync.Mutex
		n        int
		wg       sync.WaitGroup
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Errorf("upgrade: %v", err)
			return
		}
		mu.Lock()
		i := n
		n++
		mu.Unlock()

		wg.Add(1)
		defer wg.Done()
		defer conn.Close()
		handle(i, &testConn{t: t, conn: conn, compress: streamCompressor(t, CompressionType(r.URL.Query().Get("compress")))})
	}))
	t.Cleanup(func() {
		server.CloseClientConnections()
		server.Close()
		wg.Wait()
	})

	opts = append([]ConfigOpt{
		WithURL("ws" + strings.TrimPrefix(server.URL, "http")),
		WithEnableResumeURL(false),
		WithCompression(CompressionNone),
		WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	}, opts...)
	return New("token", eventHandler, opts...)
}

func openTestGateway(t *testing.T, g Gateway) {
	t.Helper()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := g.Open(ctx); err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		g.Close(ctx)
	})
}

// Open connects at once: the backoff waits only between tries that failed
func TestGatewayOpenConnectsAtOnce(t *testing.T) {
	t.Parallel()

	g := newTestGateway(t, func(n int, c *testConn) { c.serve(time.Minute, nil) })
	start := time.Now()
	openTestGateway(t, g)
	if took := time.Since(start); took > 500*time.Millisecond {
		t.Fatalf("Open took %s, want no wait before the first try", took)
	}
}

// Close stops the heartbeat started for the connection it closes, which runs on its own goroutine
func TestGatewayCloseStopsHeartbeat(t *testing.T) {
	t.Parallel()

	g := newTestGateway(t, func(n int, c *testConn) { c.serve(time.Minute, nil) })
	openTestGateway(t, g)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.Close(ctx)
}

// The sequence and session are written by the read loop and read by the caller, the heartbeat and reconnects
func TestGatewaySessionState(t *testing.T) {
	t.Parallel()

	const last = 200
	g := newTestGateway(t, func(n int, c *testConn) {
		c.serve(time.Minute, func() {
			for s := 2; s <= last; s++ {
				if err := c.write(OpcodeDispatch, s, "TEST_EVENT", `{}`); err != nil {
					return
				}
			}
		})
	})
	openTestGateway(t, g)

	deadline := time.Now().Add(5 * time.Second)
	for {
		sequence := g.LastSequenceReceived()
		if sequence != nil && *sequence == last {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("last sequence received: %v, want %d", sequence, last)
		}
		time.Sleep(time.Millisecond)
	}
	if sessionID := g.SessionID(); sessionID == nil || *sessionID != "session" {
		t.Fatalf("session id: %v, want session", sessionID)
	}
}

// Latency reads the heartbeat times the heartbeat goroutine and the read loop write
func TestGatewayLatency(t *testing.T) {
	t.Parallel()

	g := newTestGateway(t, func(n int, c *testConn) { c.serve(10*time.Millisecond, nil) })
	openTestGateway(t, g)

	for range 200 {
		_ = g.Latency()
		time.Sleep(time.Millisecond)
	}
}

// slowUnlockRateLimiter lets every command through, but returns from Unlock only a while after the command was
// written, as a busy process may
type slowUnlockRateLimiter struct{ delay time.Duration }

func (slowUnlockRateLimiter) Close(context.Context)                              {}
func (slowUnlockRateLimiter) Reset()                                             {}
func (slowUnlockRateLimiter) Wait(context.Context, RateLimiterCommandType) error { return nil }
func (l slowUnlockRateLimiter) Unlock()                                          { time.Sleep(l.delay) }

// A heartbeat ACK read before sendHeartbeat returns still answers that heartbeat
func TestGatewayHeartbeatACKBeforeSendReturns(t *testing.T) {
	t.Parallel()

	closed := make(chan error, 1)
	g := newTestGateway(t, func(n int, c *testConn) {
		if err := c.write(OpcodeHello, 0, "", `{"heartbeat_interval":100}`); err != nil {
			return
		}
		for {
			frame, err := c.read()
			if err != nil {
				closed <- err
				return
			}
			switch frame.Op {
			case OpcodeIdentify:
				err = c.write(OpcodeDispatch, 1, EventTypeReady, `{"v":10,"session_id":"session"}`)
			case OpcodeHeartbeat:
				err = c.write(OpcodeHeartbeatACK, 0, "", "")
			}
			if err != nil {
				return
			}
		}
	}, WithRateLimiterFunc(func() RateLimiter { return slowUnlockRateLimiter{delay: 20 * time.Millisecond} }))
	openTestGateway(t, g)

	select {
	case err := <-closed:
		t.Fatalf("gateway closed a healthy connection: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
}

// presenceServer reports the presence of every IDENTIFY, and invalidates the first session on its first PRESENCE_UPDATE,
// so the Gateway identifies again
func presenceServer(identified chan<- string) func(n int, c *testConn) {
	return func(n int, c *testConn) {
		if err := c.write(OpcodeHello, 0, "", `{"heartbeat_interval":60000}`); err != nil {
			return
		}
		invalidated := false
		for {
			frame, err := c.read()
			if err != nil {
				return
			}
			switch frame.Op {
			case OpcodeIdentify:
				var d struct {
					Presence json.RawMessage `json:"presence"`
				}
				_ = json.Unmarshal(frame.D, &d)
				identified <- string(d.Presence)
				err = c.write(OpcodeDispatch, 1, EventTypeReady, `{"v":10,"session_id":"session"}`)
			case OpcodePresenceUpdate:
				if n == 0 && !invalidated {
					invalidated = true
					err = c.write(OpcodeInvalidSession, 0, "", "false")
				}
			}
			if err != nil {
				return
			}
		}
	}
}

func nextIdentify(t *testing.T, identified <-chan string) string {
	t.Helper()

	select {
	case presence := <-identified:
		return presence
	case <-time.After(10 * time.Second):
		t.Fatal("no identify")
		return ""
	}
}

// Identify properties set empty are sent empty, not as the defaults, which name the host's OS and the library
func TestGatewayIdentifyPropertiesSetEmpty(t *testing.T) {
	t.Parallel()

	properties := make(chan IdentifyCommandDataProperties, 1)
	g := newTestGateway(t, func(n int, c *testConn) {
		if err := c.write(OpcodeHello, 0, "", `{"heartbeat_interval":60000}`); err != nil {
			return
		}
		frame, err := c.read()
		if err != nil || frame.Op != OpcodeIdentify {
			return
		}
		var d struct {
			Properties IdentifyCommandDataProperties `json:"properties"`
		}
		_ = json.Unmarshal(frame.D, &d)
		properties <- d.Properties
		_ = c.write(OpcodeDispatch, 1, EventTypeReady, `{"v":10,"session_id":"session"}`)
		for {
			if _, err = c.read(); err != nil {
				return
			}
		}
	}, WithOS(""), WithBrowser(""), WithDevice(""))
	openTestGateway(t, g)

	select {
	case sent := <-properties:
		if sent != (IdentifyCommandDataProperties{}) {
			t.Fatalf("identify properties: %+v, want them empty as set", sent)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no identify")
	}
}

// A presence sent is sent again when the Gateway identifies again
func TestGatewayPresenceKeptForIdentify(t *testing.T) {
	t.Parallel()

	identified := make(chan string, 2)
	g := newTestGateway(t, presenceServer(identified))
	openTestGateway(t, g)
	nextIdentify(t, identified)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := g.Send(ctx, OpcodePresenceUpdate, MessageDataPresenceUpdate{Status: discord.OnlineStatusDND}); err != nil {
		t.Fatal(err)
	}

	if presence := nextIdentify(t, identified); !strings.Contains(presence, `"status":"dnd"`) {
		t.Fatalf("identify presence: %s, want the dnd status sent", presence)
	}
}

// Changing the presence, as bot.Client.SetPresence does, while the Gateway identifies
func TestGatewayPresenceWhileIdentifying(t *testing.T) {
	t.Parallel()

	identified := make(chan string, 2)
	g := newTestGateway(t, presenceServer(identified), WithPresenceOpts(WithOnlineStatus(discord.OnlineStatusOnline)))
	openTestGateway(t, g)
	nextIdentify(t, identified)

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for {
			select {
			case <-done:
				return
			default:
			}
			presence := g.Presence()
			WithOnlineStatus(discord.OnlineStatusIdle)(presence)
			_ = g.Send(ctx, OpcodePresenceUpdate, *presence)
			time.Sleep(time.Millisecond)
		}
	}()
	defer wg.Wait()
	defer close(done)

	if presence := nextIdentify(t, identified); !strings.Contains(presence, `"status":"idle"`) {
		t.Fatalf("identify presence: %s, want the idle status sent", presence)
	}
}

// A command waiting out the rate limit holds no heartbeat back. It waited holding connMu, which every heartbeat
// takes, so a bot that had spent its command budget sent no heartbeat until the minute was up, and Discord dropped
// the connection
func TestGatewayHeartbeatWhileSendRateLimited(t *testing.T) {
	t.Parallel()

	acks := make(chan struct{}, 64)
	g := newTestGatewayWithHandler(t, func(n int, c *testConn) { c.serve(20*time.Millisecond, nil) }, func(_ Gateway, eventType EventType, _ int, _ EventData) {
		if eventType == EventTypeHeartbeatAck {
			select {
			case acks <- struct{}{}:
			default:
			}
		}
	}, WithRateLimiterConfigOpts(WithCommandsPerMinute(40), WithReservedCommandSlots(39)))
	openTestGateway(t, g)

	// The identify took one command, this one the last a normal command may: the next waits out the minute
	if err := g.Send(context.Background(), OpcodePresenceUpdate, MessageDataPresenceUpdate{}); err != nil {
		t.Fatal(err)
	}

	waiting, cancel := context.WithCancel(context.Background())
	sent := make(chan error, 1)
	go func() { sent <- g.Send(waiting, OpcodePresenceUpdate, MessageDataPresenceUpdate{}) }()
	defer func() {
		cancel()
		if err := <-sent; !errors.Is(err, context.Canceled) {
			t.Errorf("the waiting command: %v", err)
		}
	}()

	time.Sleep(100 * time.Millisecond)
	for len(acks) > 0 {
		<-acks
	}

	select {
	case <-acks:
	case <-time.After(time.Second):
		t.Fatal("no heartbeat while a command waited on the rate limit")
	}
}

// The heartbeat ACK event carries the time of the ACK before it, and of this one
func TestGatewayHeartbeatAckEvent(t *testing.T) {
	t.Parallel()

	acks := make(chan EventHeartbeatAck, 16)
	g := newTestGatewayWithHandler(t, func(n int, c *testConn) { c.serve(10*time.Millisecond, nil) }, func(_ Gateway, eventType EventType, _ int, event EventData) {
		if eventType == EventTypeHeartbeatAck {
			select {
			case acks <- event.(EventHeartbeatAck):
			default:
			}
		}
	})
	openTestGateway(t, g)

	var previous time.Time
	for i := range 3 {
		select {
		case ack := <-acks:
			if i > 0 && !ack.LastHeartbeat.Equal(previous) {
				t.Fatalf("ack %d: LastHeartbeat %s, want the previous ack's %s", i, ack.LastHeartbeat, previous)
			}
			if !ack.LastHeartbeat.Before(ack.NewHeartbeat) {
				t.Fatalf("ack %d: LastHeartbeat %s is not before NewHeartbeat %s", i, ack.LastHeartbeat, ack.NewHeartbeat)
			}
			previous = ack.NewHeartbeat
		case <-time.After(5 * time.Second):
			t.Fatal("no heartbeat ack")
		}
	}
}

// A frame whose data doesn't decode, such as a channel of a type this version doesn't know, is skipped: the frame was
// read whole, and the connection and its stream go on
func TestGatewaySkipsUndecodableData(t *testing.T) {
	t.Parallel()

	for _, compression := range []CompressionType{CompressionNone, CompressionZlibStream, CompressionZstdStream} {
		t.Run(compression.String(), func(t *testing.T) {
			t.Parallel()

			closed := make(chan error, 1)
			g := newTestGateway(t, func(n int, c *testConn) {
				if n > 0 {
					closed <- errors.New("reconnected")
					return
				}
				c.serve(time.Minute, func() {
					_ = c.write(OpcodeDispatch, 2, EventTypeChannelCreate, `{"id":"1","type":999}`)
					// Decoded as it streams in, and cut short by the error
					_ = c.write(OpcodeDispatch, 3, EventTypeMessageCreate, `{"id":"1","channel_id":"2","content":5,"author":{"id":"3"}}`)
					_ = c.write(OpcodeDispatch, 4, "TEST_EVENT", `{}`)
				})
			}, WithCompression(compression))
			openTestGateway(t, g)

			deadline := time.After(5 * time.Second)
			for {
				if sequence := g.LastSequenceReceived(); sequence != nil && *sequence == 4 {
					break
				}
				select {
				case err := <-closed:
					t.Fatalf("connection closed: %v", err)
				case <-deadline:
					t.Fatalf("last sequence received: %v, want 4", g.LastSequenceReceived())
				case <-time.After(time.Millisecond):
				}
			}
			if status := g.Status(); status != StatusReady {
				t.Fatalf("status: %s, want Ready", status)
			}
		})
	}
}

// Close stops a reconnect that is waiting to dial
func TestGatewayCloseStopsReconnect(t *testing.T) {
	t.Parallel()

	failed := make(chan struct{})
	reconnected := make(chan struct{}, 1)
	g := newTestGateway(t, func(n int, c *testConn) {
		switch n {
		case 0:
			// drop the connection once READY is sent, as a network failure would
			c.serve(time.Minute, func() { _ = c.conn.UnderlyingConn().Close() })
		case 1:
			// the reconnect's first try fails, so it waits before the next
			_ = c.conn.UnderlyingConn().Close()
			close(failed)
		default:
			reconnected <- struct{}{}
			c.serve(time.Minute, nil)
		}
	})
	openTestGateway(t, g)

	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway did not try to reconnect")
	}

	// the gateway now waits a second before it tries again
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.Close(ctx)

	select {
	case <-reconnected:
		t.Fatal("the gateway reconnected after Close")
	case <-time.After(2500 * time.Millisecond):
	}
	if status := g.Status(); status != StatusDisconnected {
		t.Fatalf("status: %s, want Disconnected", status)
	}
}

// An Open whose context ends before it has a connection leaves the Gateway disconnected, not connecting
func TestGatewayFailedOpenDisconnected(t *testing.T) {
	t.Parallel()

	// accepts the connection but never answers the upgrade
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
		}
	}()

	g := New("token", nil, WithURL("ws://"+listener.Addr().String()), WithLogger(slog.New(slog.DiscardHandler)))
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err = g.Open(ctx); err == nil {
		t.Fatal("open succeeded")
	}
	if status := g.Status(); status != StatusDisconnected {
		t.Fatalf("status: %s, want Disconnected", status)
	}
}

// A reconnect the read loop began just before Close doesn't connect once it runs: the Gateway stays disconnected
func TestGatewayReconnectBegunBeforeClose(t *testing.T) {
	t.Parallel()

	var connections atomic.Int32
	g := newTestGateway(t, func(n int, c *testConn) {
		connections.Add(1)
		c.serve(time.Minute, nil)
	}).(*gatewayImpl)
	openTestGateway(t, g)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// what the read loop does before it starts the reconnect, whose goroutine runs only after Close
	lifetime := g.closeWithCode(ctx, nil, websocket.CloseServiceRestart, "reconnecting")
	g.Close(ctx)
	g.reconnect(lifetime)

	if status := g.Status(); status != StatusDisconnected {
		t.Fatalf("status: %s, want Disconnected", status)
	}
	if n := connections.Load(); n != 1 {
		t.Fatalf("%d connections, want only the first", n)
	}
}

// A reconnect waiting to dial when Close comes ends with it: once the Gateway is open again, it neither dials nor
// reports the open connection as its failure
func TestGatewayReopenEndsWaitingReconnect(t *testing.T) {
	t.Parallel()

	failed := make(chan struct{})
	reported := make(chan error, 1)
	g := newTestGateway(t, func(n int, c *testConn) {
		switch n {
		case 0:
			// drop the connection once READY is sent, as a network failure would
			c.serve(time.Minute, func() { _ = c.conn.UnderlyingConn().Close() })
		case 1:
			// the reconnect's first try fails, so it waits before the next
			_ = c.conn.UnderlyingConn().Close()
			close(failed)
		default:
			c.serve(time.Minute, nil)
		}
	}, WithCloseHandler(func(_ Gateway, err error, _ bool) {
		select {
		case reported <- err:
		default:
		}
	}))
	openTestGateway(t, g)

	select {
	case <-failed:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway did not try to reconnect")
	}

	// the reconnect now waits a second before it tries again
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	g.Close(ctx)
	openTestGateway(t, g)

	select {
	case err := <-reported:
		t.Fatalf("the reconnect from before Close reported: %v", err)
	case <-time.After(2500 * time.Millisecond):
	}
	if status := g.Status(); status != StatusReady {
		t.Fatalf("status: %s, want Ready", status)
	}
}

// resumeServer serves a session that the first connection identifies and drops after READY. failResume answers the
// first RESUME instead of the server. It reports the opcode each later connection starts with, and the close code the
// client sends on the connection where the resume failed
func resumeServer(failResume func(c *testConn), started chan<- Opcode, clientClose chan<- int) func(n int, c *testConn) {
	return func(n int, c *testConn) {
		if err := c.write(OpcodeHello, 0, "", `{"heartbeat_interval":60000}`); err != nil {
			return
		}
		frame, err := c.read()
		if err != nil {
			return
		}
		if n > 0 {
			started <- frame.Op
		}
		switch {
		case n == 0 && frame.Op == OpcodeIdentify:
			_ = c.write(OpcodeDispatch, 1, EventTypeReady, `{"v":10,"session_id":"session"}`)
			_ = c.conn.UnderlyingConn().Close()
			return
		case n == 1 && frame.Op == OpcodeResume:
			failResume(c)
			for {
				if _, err = c.read(); err != nil {
					var closeErr *websocket.CloseError
					if errors.As(err, &closeErr) {
						clientClose <- closeErr.Code
					} else {
						clientClose <- 0
					}
					return
				}
			}
		}
		// later connections: ready or resumed
		switch frame.Op {
		case OpcodeIdentify:
			_ = c.write(OpcodeDispatch, 2, EventTypeReady, `{"v":10,"session_id":"session2"}`)
		case OpcodeResume:
			_ = c.write(OpcodeDispatch, 0, EventTypeResumed, `{}`)
		}
		for {
			if _, err = c.read(); err != nil {
				return
			}
		}
	}
}

// A resume that fails before RESUMED keeps the session to resume on the next try, unless Discord ended it
func TestGatewayFailedResume(t *testing.T) {
	t.Parallel()

	for _, tt := range []struct {
		name       string
		failResume func(c *testConn)
		want       Opcode
	}{
		{"reconnect", func(c *testConn) { _ = c.write(OpcodeReconnect, 0, "", "") }, OpcodeResume},
		{"resumable invalid session", func(c *testConn) { _ = c.write(OpcodeInvalidSession, 0, "", "true") }, OpcodeResume},
		{"dropped", func(c *testConn) { _ = c.conn.UnderlyingConn().Close() }, OpcodeResume},
		{"invalid session", func(c *testConn) { _ = c.write(OpcodeInvalidSession, 0, "", "false") }, OpcodeIdentify},
		{"invalid seq", func(c *testConn) {
			_ = c.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(CloseEventCodeInvalidSeq.Code, "Invalid seq"))
		}, OpcodeIdentify},
		{"session timed out", func(c *testConn) {
			_ = c.conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(CloseEventCodeSessionTimed.Code, "Session timed out"))
		}, OpcodeIdentify},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			started := make(chan Opcode, 4)
			clientClose := make(chan int, 1)
			g := newTestGateway(t, resumeServer(tt.failResume, started, clientClose))
			openTestGateway(t, g)

			next := func() Opcode {
				select {
				case op := <-started:
					return op
				case <-time.After(10 * time.Second):
					t.Fatal("no connection")
					return 0
				}
			}
			if op := next(); op != OpcodeResume {
				t.Fatalf("after the drop the gateway sent opcode %d, want a resume", op)
			}
			if op := next(); op != tt.want {
				t.Fatalf("after the failed resume the gateway sent opcode %d, want %d", op, tt.want)
			}
			if tt.want == OpcodeResume {
				select {
				case code := <-clientClose:
					if code == websocket.CloseNormalClosure || code == websocket.CloseGoingAway {
						t.Fatalf("the gateway closed the resumed session with %d, which ends it at Discord", code)
					}
				default:
				}
			}
		})
	}
}

// listenGoroutines counts the read loops running in this process
func listenGoroutines() int {
	buf := make([]byte, 1<<20)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), "(*gatewayImpl).listen(")
}

// An Open whose context ends before READY leaves no read loop behind. Not parallel: it counts goroutines
func TestGatewayOpenTimeoutStopsListen(t *testing.T) {
	g := newTestGateway(t, func(n int, c *testConn) {
		// never READY
		if err := c.write(OpcodeHello, 0, "", `{"heartbeat_interval":60000}`); err != nil {
			return
		}
		for {
			if _, err := c.read(); err != nil {
				return
			}
		}
	})
	before := listenGoroutines()

	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := g.Open(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("open: %v, want %v", err, context.DeadlineExceeded)
	}

	deadline := time.Now().Add(2 * time.Second)
	for listenGoroutines() > before {
		if time.Now().After(deadline) {
			t.Fatalf("%d read loops left running after Open failed", listenGoroutines()-before)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Close while the read loop decodes a compressed stream
func TestGatewayCloseWhileReading(t *testing.T) {
	t.Parallel()

	for _, compression := range []CompressionType{CompressionZlibStream, CompressionZstdStream} {
		t.Run(compression.String(), func(t *testing.T) {
			t.Parallel()

			g := newTestGateway(t, func(n int, c *testConn) {
				c.serve(time.Minute, func() {
					go func() {
						for s := 2; ; s++ {
							if err := c.write(OpcodeDispatch, s, "TEST_EVENT", `{"padding":"`+strings.Repeat("x", 4096)+`"}`); err != nil {
								return
							}
						}
					}()
				})
			}, WithCompression(compression))
			openTestGateway(t, g)

			deadline := time.Now().Add(5 * time.Second)
			for {
				if sequence := g.LastSequenceReceived(); sequence != nil && *sequence > 100 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("no events")
				}
				time.Sleep(time.Millisecond)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			g.Close(ctx)
		})
	}
}
