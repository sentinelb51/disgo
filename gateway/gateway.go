package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"

	"github.com/disgoorg/disgo/discord"
	"github.com/disgoorg/disgo/internal/ctxhelper"
)

// Version defines which Discord API version disgo should use to connect to the gateway.
//
// See: https://discord.com/developers/docs/reference#api-versioning-api-versions
const Version = 10

// URL is the default URL used to connect to the Discord gateway.
//
// See: https://discord.com/developers/docs/events/gateway#connecting
const URL = "wss://gateway.discord.gg"

const maximumConnectDelay = 60 * time.Second

// Status is the state that the client is currently in.
type Status int

// IsConnected returns whether the [Gateway] is connected.
func (s Status) IsConnected() bool {
	switch s {
	case StatusWaitingForHello, StatusIdentifying, StatusWaitingForReady, StatusReady:
		return true
	default:
		return false
	}
}

// String returns the string representation of the [Status].
func (s Status) String() string {
	switch s {
	case StatusUnconnected:
		return "Unconnected"
	case StatusConnecting:
		return "Connecting"
	case StatusWaitingForHello:
		return "WaitingForHello"
	case StatusIdentifying:
		return "Identifying"
	case StatusResuming:
		return "Resuming"
	case StatusWaitingForReady:
		return "WaitingForReady"
	case StatusReady:
		return "Ready"
	case StatusDisconnected:
		return "Disconnected"
	default:
		return "Unknown"
	}
}

// Status values indicating how far along the client is in connecting.
const (
	// StatusUnconnected is the initial state when a new [Gateway] is created.
	StatusUnconnected Status = iota

	// StatusConnecting is the state when the client is connecting to the Discord gateway.
	StatusConnecting

	// StatusWaitingForHello is the state when the [Gateway] is waiting for the first [OpcodeHello] packet.
	StatusWaitingForHello

	// StatusIdentifying is the state when the [Gateway] received its first [OpcodeHello] packet and now sends a [OpcodeIdentify] packet.
	StatusIdentifying

	// StatusResuming is the state when the [Gateway] received its first [OpcodeHello] packet and now sends a [OpcodeResume] packet.
	StatusResuming

	// StatusWaitingForReady is the state when the [Gateway] sent a [OpcodeIdentify] or [OpcodeResume] packet and now waits for a [OpcodeDispatch] with [EventTypeReady] packet.
	StatusWaitingForReady

	// StatusReady is the state when the [Gateway] received a [OpcodeDispatch] with [EventTypeReady] packet.
	StatusReady

	// StatusDisconnected is the state when the [Gateway] is disconnected.
	// Either due to an error or because the Gateway was closed gracefully.
	StatusDisconnected
)

type (
	// EventHandlerFunc is a function that is called when an event is received.
	EventHandlerFunc func(gateway Gateway, eventType EventType, sequenceNumber int, event EventData)

	// CreateFunc is a type that is used to create new [Gateway] instances.
	CreateFunc func(token string, eventHandlerFunc EventHandlerFunc, opts ...ConfigOpt) Gateway

	// CloseHandlerFunc is a function that is called when the [Gateway] is closed.
	CloseHandlerFunc func(gateway Gateway, err error, reconnect bool)
)

// Gateway is a single connection to the Discord Gateway, which is used to receive events and send gateway commands.
//
// See: https://discord.com/developers/docs/events/gateway
type Gateway interface {
	// ShardID returns the shard ID that this Gateway is configured to use.
	ShardID() int

	// ShardCount returns the total number of shards that this Gateway is configured to use.
	ShardCount() int

	// SessionID returns the session ID that is used by this Gateway.
	// This may be nil if the Gateway was never connected to Discord, was gracefully closed with [websocket.CloseNormalClosure] or [websocket.CloseGoingAway].
	SessionID() *string

	// LastSequenceReceived returns the last sequence number that was received by the Gateway.
	// This may be nil if the Gateway was never connected to Discord, was gracefully closed with [websocket.CloseNormalClosure] or [websocket.CloseGoingAway].
	LastSequenceReceived() *int

	// ResumeURL returns the resume_gateway_url that was received by the Gateway in the [EventReady] event.
	ResumeURL() *string

	// Intents returns the [Intents] that are used by this Gateway.
	Intents() Intents

	// Open connects this Gateway to the Discord API.
	// It retries with backoff until it succeeds, ctx is done or the Gateway is closed.
	Open(ctx context.Context) error

	// Close gracefully closes the Gateway with the [websocket.CloseNormalClosure] code, and stops reconnecting until
	// the next Open.
	// If the context is done, the Gateway connection will be killed.
	// It also stops a running reconnect.
	Close(ctx context.Context)

	// CloseWithCode closes the Gateway with the given code & message, and stops reconnecting until the next Open.
	// If the context is done, the Gateway connection will be killed.
	// It also stops a running reconnect.
	CloseWithCode(ctx context.Context, code int, message string)

	// Status returns the [Status] of the Gateway.
	Status() Status

	// Send sends a message to the Discord gateway with the opCode and data.
	// If context is deadline exceeds, the message sending will be aborted.
	Send(ctx context.Context, op Opcode, data MessageData) error

	// Latency returns the latency of the Gateway.
	// This is calculated by the time it takes to send a heartbeat and receive a heartbeat ack by discord.
	Latency() time.Duration

	// Presence returns a copy of the current presence ([MessageDataPresenceUpdate]) of the Gateway: the one set with
	// [WithPresenceOpts], or the last one sent with [OpcodePresenceUpdate]. It is sent again when the Gateway
	// identifies.
	Presence() *MessageDataPresenceUpdate
}

var _ Gateway = (*gatewayImpl)(nil)

// New creates a new [Gateway] instance with the provided token, eventHandlerFunc and [ConfigOpt] options.
func New(token string, eventHandlerFunc EventHandlerFunc, opts ...ConfigOpt) Gateway {
	cfg := defaultConfig()
	cfg.apply(opts)

	g := &gatewayImpl{
		config:           cfg,
		eventHandlerFunc: eventHandlerFunc,
		token:            token,
		status:           StatusUnconnected,
		session: session{
			id:        cfg.SessionID,
			sequence:  cfg.LastSequenceReceived,
			resumeURL: cfg.ResumeURL,
		},
	}
	// the Gateway isn't open yet, so its lifetime starts out done
	g.lifetimeCtx, g.lifetimeCancel = context.WithCancel(context.Background())
	g.lifetimeCancel()
	return g
}

// session holds the state required to resume a gateway session. Empty values mean there is nothing to resume.
type session struct {
	id        string
	sequence  int
	resumeURL string
}

func (s session) canResume() bool {
	return s.id != "" && s.sequence != 0
}

type gatewayImpl struct {
	config           config
	eventHandlerFunc EventHandlerFunc
	token            string

	conn            transport
	rateLimiter     RateLimiter
	connMu          sync.Mutex
	heartbeatCancel context.CancelFunc
	status          Status
	statusMu        sync.Mutex
	session         session
	sessionMu       sync.Mutex // guards session
	presenceMu      sync.Mutex // guards config.Presence

	heartbeatInterval     time.Duration
	heartbeatMu           sync.Mutex // guards lastHeartbeatSent and lastHeartbeatReceived
	lastHeartbeatSent     time.Time
	lastHeartbeatReceived time.Time

	// lifetimeCtx lives from Open until Close. Connecting and reconnecting stop when it's done.
	lifetimeMu     sync.Mutex
	lifetimeCtx    context.Context
	lifetimeCancel context.CancelFunc
}

func (g *gatewayImpl) ShardID() int {
	return g.config.ShardID
}

func (g *gatewayImpl) ShardCount() int {
	return g.config.ShardCount
}

func (g *gatewayImpl) SessionID() *string {
	s := g.getSession()
	if s.id == "" {
		return nil
	}
	return &s.id
}

func (g *gatewayImpl) LastSequenceReceived() *int {
	s := g.getSession()
	if s.sequence == 0 {
		return nil
	}
	return &s.sequence
}

func (g *gatewayImpl) ResumeURL() *string {
	s := g.getSession()
	if s.resumeURL == "" {
		return nil
	}
	return &s.resumeURL
}

func (g *gatewayImpl) getSession() session {
	g.sessionMu.Lock()
	defer g.sessionMu.Unlock()
	return g.session
}

func (g *gatewayImpl) clearSession() {
	g.sessionMu.Lock()
	defer g.sessionMu.Unlock()
	g.session = session{}
}

func (g *gatewayImpl) Intents() Intents {
	return g.config.Intents
}

func (g *gatewayImpl) Open(ctx context.Context) error {
	g.lifetimeMu.Lock()
	if g.lifetimeCtx.Err() != nil {
		g.lifetimeCtx, g.lifetimeCancel = context.WithCancel(context.Background())
	}
	lifetimeCtx := g.lifetimeCtx
	g.lifetimeMu.Unlock()

	// stop opening when the Gateway is closed meanwhile
	ctx, cancel := ctxhelper.Merge(ctx, lifetimeCtx)
	defer cancel()

	return g.doReconnect(ctx)
}

// lifetime returns the context that lives from Open until Close. It's done while the Gateway isn't open.
func (g *gatewayImpl) lifetime() context.Context {
	g.lifetimeMu.Lock()
	defer g.lifetimeMu.Unlock()

	return g.lifetimeCtx
}

func (g *gatewayImpl) open(ctx context.Context) error {
	g.config.Logger.DebugContext(ctx, "opening gateway connection", slog.String("compression", g.config.Compression.String()))

	g.connMu.Lock()
	if g.conn != nil {
		g.connMu.Unlock()
		return discord.ErrGatewayAlreadyConnected
	}
	g.statusMu.Lock()
	g.status = StatusConnecting
	g.statusMu.Unlock()

	s := g.getSession()
	if !s.canResume() {
		if err := g.config.IdentifyRateLimiter.Wait(ctx, g.config.ShardID); err != nil {
			g.config.Logger.ErrorContext(ctx, "failed to wait for identify rate limiter", slog.Any("err", err))
			// failed before it had a connection: the Gateway is left disconnected, as it was
			g.statusMu.Lock()
			g.status = StatusDisconnected
			g.statusMu.Unlock()
			g.connMu.Unlock()
			return fmt.Errorf("failed to wait for identify rate limiter: %w", err)
		}
		defer g.config.IdentifyRateLimiter.Unlock(g.config.ShardID)
	}

	wsURL := g.config.URL
	if s.resumeURL != "" && g.config.EnableResumeURL {
		wsURL = s.resumeURL
	}

	values := url.Values{}
	values.Set("v", strconv.Itoa(Version))
	values.Set("encoding", "json")

	if g.config.Compression.IsStreamCompression() {
		values.Set("compress", string(g.config.Compression))
	}

	gatewayURL := wsURL + "?" + values.Encode()

	g.heartbeatMu.Lock()
	g.lastHeartbeatSent = time.Now()
	g.heartbeatMu.Unlock()
	conn, rs, err := g.config.Dialer.DialContext(ctx, gatewayURL, nil)
	if err != nil {
		var body []byte
		if rs != nil {
			defer func() { _ = rs.Body.Close() }()
			data, readErr := io.ReadAll(rs.Body)
			if readErr != nil {
				g.config.Logger.ErrorContext(ctx, "error while reading response body", slog.Any("err", readErr))
			}
			body = data
		}

		g.config.Logger.ErrorContext(ctx, "error connecting to the gateway",
			slog.Any("err", err),
			slog.String("url", gatewayURL),
			slog.String("body", string(body)),
		)
		g.statusMu.Lock()
		g.status = StatusDisconnected
		g.statusMu.Unlock()
		g.connMu.Unlock()
		return err
	}

	conn.SetCloseHandler(func(code int, text string) error {
		return nil
	})

	t := newTransport(g.config.Compression, conn, g.config.Logger, g.config.EnableRawEvents)
	g.conn = t
	// the heartbeat lives as long as this connection: closeWithCode cancels it together with closing the connection
	heartbeatCtx, heartbeatCancel := context.WithCancel(context.Background())
	g.heartbeatCancel = heartbeatCancel
	// A new connection gets a fresh command budget, under connMu like every other use of the limiter
	g.rateLimiter = g.config.RateLimiterFunc()
	g.statusMu.Lock()
	g.status = StatusWaitingForHello
	g.statusMu.Unlock()
	g.connMu.Unlock()

	var readyOnce sync.Once
	// buffered: once open returned on ctx.Done, nothing receives, and listen must not block on its send
	readyChan := make(chan error, 1)
	go g.listen(heartbeatCtx, t, func(err error) { // nolint:gosec
		readyOnce.Do(func() {
			readyChan <- err
			close(readyChan)
		})
	})

	select {
	case <-ctx.Done():
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		g.closeWithCode(closeCtx, t, websocket.CloseNormalClosure, "Shutting down")
		return ctx.Err()
	case err = <-readyChan:
		if err != nil {
			closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			// not CloseNormalClosure, which would end the session at Discord and here: a resume that failed is tried again
			g.closeWithCode(closeCtx, t, websocket.CloseServiceRestart, "reconnecting")
			return fmt.Errorf("failed to open gateway connection: %w", err)
		}
	}

	return nil
}

func (g *gatewayImpl) Close(ctx context.Context) {
	g.CloseWithCode(ctx, websocket.CloseNormalClosure, "Shutting down")
}

func (g *gatewayImpl) CloseWithCode(ctx context.Context, code int, message string) {
	// cancelled first: an open waiting on the identify rate limiter or the dial holds connMu, which closeWithCode takes
	g.lifetimeMu.Lock()
	g.lifetimeCancel()
	g.lifetimeMu.Unlock()

	g.closeWithCode(ctx, nil, code, message)
}

// closeWithCode closes conn, or the current connection when conn is nil, like CloseWithCode, but leaves reconnecting to
// the caller. It returns the lifetime conn was open in, to reconnect in, or nil when conn has been replaced: the read
// loop and heartbeat of a replaced connection leave the new one alone
func (g *gatewayImpl) closeWithCode(ctx context.Context, conn transport, code int, message string) context.Context {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	if conn != nil && g.conn != conn {
		return nil
	}
	if g.conn != nil {
		g.config.Logger.DebugContext(ctx, "closing heartbeat goroutine")
		g.heartbeatCancel()

		// The rate limiter is left as it is: a send still waiting on it finds the connection gone and sends
		// nothing, and the next connection gets a fresh one
		g.config.Logger.DebugContext(ctx, "closing gateway connection", slog.Int("code", code), slog.String("message", message))
		if err := g.conn.WriteClose(code, message); err != nil && !errors.Is(err, websocket.ErrCloseSent) {
			g.config.Logger.DebugContext(ctx, "error writing close code", slog.Any("err", err))
		}
		_ = g.conn.Close()
		g.conn = nil

		// clear resume data as we closed gracefully
		if code == websocket.CloseNormalClosure || code == websocket.CloseGoingAway {
			g.clearSession()
		}
	}
	g.statusMu.Lock()
	g.status = StatusDisconnected
	g.statusMu.Unlock()
	return g.lifetime()
}

// setStatusOf sets the status of conn while it is the current connection
func (g *gatewayImpl) setStatusOf(conn transport, status Status) {
	g.connMu.Lock()
	defer g.connMu.Unlock()
	if g.conn == conn {
		g.statusMu.Lock()
		g.status = status
		g.statusMu.Unlock()
	}
}

func (g *gatewayImpl) Status() Status {
	g.statusMu.Lock()
	defer g.statusMu.Unlock()
	return g.status
}

func (g *gatewayImpl) Send(ctx context.Context, op Opcode, d MessageData) error {
	// not held while sending: closeWithCode takes statusMu under connMu, which sendInternal waits for
	if g.Status() != StatusReady {
		return discord.ErrShardNotReady
	}

	if err := g.sendInternal(ctx, nil, NormalCommandType, op, d); err != nil {
		return err
	}

	// keep the presence sent, so the next identify sends it again
	if op == OpcodePresenceUpdate {
		var presence MessageDataPresenceUpdate
		switch p := d.(type) {
		case MessageDataPresenceUpdate:
			presence = p
		case *MessageDataPresenceUpdate:
			presence = *p
		default:
			return nil
		}
		g.presenceMu.Lock()
		g.config.Presence = &presence
		g.presenceMu.Unlock()
	}
	return nil
}

// sendInternal sends on conn, or the current connection when conn is nil, while it is the current one
func (g *gatewayImpl) sendInternal(ctx context.Context, conn transport, commandType RateLimiterCommandType, op Opcode, d MessageData) error {
	data := Message{
		Op: op,
		D:  d,
	}

	// The wait for the rate limiter (up to a minute, once the budget is spent) holds no connMu, which every
	// heartbeat takes: waited under it, one rate-limited command held heartbeats back until Discord dropped the
	// connection. The limiter's own lock keeps sends in order
	g.connMu.Lock()
	current, limiter := g.conn, g.rateLimiter
	g.connMu.Unlock()
	if conn == nil {
		conn = current
	}
	if conn == nil || conn != current {
		return discord.ErrShardNotConnected
	}

	if err := limiter.Wait(ctx, commandType); err != nil {
		// A wait that ran out on a connection since replaced is that connection's end, not the new one's failure: a
		// heartbeat would close the new one for it
		g.connMu.Lock()
		replaced := g.conn != conn
		g.connMu.Unlock()
		if replaced {
			return discord.ErrShardNotConnected
		}
		return err
	}
	defer limiter.Unlock()

	g.connMu.Lock()
	defer g.connMu.Unlock()
	// Sent on the connection it waited for, or not at all: a new connection is a new session, with a budget of its
	// own, for which a heartbeat or command of the old one is wrong
	if g.conn != conn {
		return discord.ErrShardNotConnected
	}
	// A command goes to a ready connection alone: Send saw the status before taking conn, which may be a new one not
	// yet identified, which Discord closes for it. connMu is held: the status of conn, not of the one before
	if commandType != InternalCommandType && g.Status() != StatusReady {
		return discord.ErrShardNotReady
	}
	return conn.WriteMessage(data)
}

func (g *gatewayImpl) Latency() time.Duration {
	g.heartbeatMu.Lock()
	defer g.heartbeatMu.Unlock()
	return g.lastHeartbeatReceived.Sub(g.lastHeartbeatSent)
}

func (g *gatewayImpl) Presence() *MessageDataPresenceUpdate {
	g.presenceMu.Lock()
	defer g.presenceMu.Unlock()
	if g.config.Presence == nil {
		return nil
	}
	// a copy: the stored one is read by identify on another goroutine, and changed only by Send
	presence := *g.config.Presence
	presence.Activities = slices.Clone(presence.Activities)
	return &presence
}

func (g *gatewayImpl) doReconnect(ctx context.Context) error {
	var backoffIncrement int

	for try := 0; ; try++ {
		// closed meanwhile, or a reconnect begun just before Close
		if err := ctx.Err(); err != nil {
			return err
		}
		// The first try goes at once: Open, and a reconnect after Discord asked for one or the connection dropped,
		// waits only once a try has failed
		err := g.open(ctx)
		if err == nil {
			// Successfully connected, our job here is done
			return nil
		}

		var closeError *websocket.CloseError
		if errors.As(err, &closeError) {
			closeCode := CloseEventCodeByCode(closeError.Code)
			if !closeCode.Reconnect {
				return err
			}
		}
		if errors.Is(err, discord.ErrGatewayAlreadyConnected) || errors.Is(err, discord.ErrGatewayPayload) {
			return err
		}

		// Exponentially back off between failed tries, up to maximumConnectDelay
		delay := time.Duration(1<<backoffIncrement) * time.Second
		if delay > maximumConnectDelay {
			delay = maximumConnectDelay
		} else {
			backoffIncrement++
		}

		// the Gateway was closed meanwhile, which failed the try
		if ctx.Err() != nil {
			return ctx.Err()
		}
		g.config.Logger.ErrorContext(ctx, "failed to reconnect gateway", slog.Any("err", err), slog.Int("try", try), slog.Duration("delay", delay))

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// reconnect reconnects in the lifetime the dropped connection was open in, which Close ends
func (g *gatewayImpl) reconnect(lifetime context.Context) {
	if err := g.doReconnect(lifetime); err != nil {
		// the Gateway was closed meanwhile, nothing to report
		if lifetime.Err() != nil {
			return
		}
		g.config.Logger.Error("failed to reopen gateway", slog.Any("err", err))

		if g.config.CloseHandler != nil {
			g.config.CloseHandler(g, err, false)
		}
	}
}

func (g *gatewayImpl) heartbeat(ctx context.Context, conn transport, interval time.Duration) {
	defer g.config.Logger.Debug("exiting heartbeat goroutine")

	g.heartbeatMu.Lock()
	g.lastHeartbeatReceived = time.Now()
	g.heartbeatMu.Unlock()

	// Send heartbeats periodically every `heartbeat_interval`
	heartbeatTicker := time.NewTicker(interval)
	for {
		select {
		case <-ctx.Done():
			return

		case <-heartbeatTicker.C:
			g.heartbeatMu.Lock()
			lastHeartbeatSent, lastHeartbeatReceived := g.lastHeartbeatSent, g.lastHeartbeatReceived
			g.heartbeatMu.Unlock()
			if lastHeartbeatSent.After(lastHeartbeatReceived) {
				lastHeartbeatAgo := time.Since(lastHeartbeatReceived)
				g.config.Logger.Warn("ACK of last heartbeat not received, connection went zombie", slog.Duration("last_heartbeat_ago", lastHeartbeatAgo))
				closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
				lifetime := g.closeWithCode(closeCtx, conn, websocket.CloseServiceRestart, "heartbeat ACK not received")
				closeCancel()
				if lifetime != nil {
					go g.reconnect(lifetime)
				}
				return
			}

			g.sendHeartbeat(conn)
		}
	}
}

func (g *gatewayImpl) sendHeartbeat(conn transport) {
	g.config.Logger.Debug("sending heartbeat")

	sequence := g.getSession().sequence

	g.heartbeatMu.Lock()
	timeout := g.heartbeatInterval
	g.heartbeatMu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	// taken before sending: the ACK can be read, and lastHeartbeatReceived set, before sendInternal returns
	sent := time.Now()
	if err := g.sendInternal(ctx, conn, InternalCommandType, OpcodeHeartbeat, MessageDataHeartbeat(sequence)); err != nil {
		if errors.Is(err, discord.ErrShardNotConnected) || errors.Is(err, syscall.EPIPE) {
			return
		}
		g.config.Logger.Error("failed to send heartbeat", slog.Any("err", err))
		closeCtx, closeCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer closeCancel()
		if lifetime := g.closeWithCode(closeCtx, conn, websocket.CloseServiceRestart, "heartbeat timeout"); lifetime != nil {
			go g.reconnect(lifetime)
		}
		return
	}
	g.heartbeatMu.Lock()
	g.lastHeartbeatSent = sent
	g.heartbeatMu.Unlock()
}

func (g *gatewayImpl) identify(conn transport) error {
	g.setStatusOf(conn, StatusIdentifying)
	g.config.Logger.Debug("sending Identify command")

	g.presenceMu.Lock()
	presence := g.config.Presence
	g.presenceMu.Unlock()

	identify := MessageDataIdentify{
		Token: g.token,
		Properties: IdentifyCommandDataProperties{
			OS:      g.config.OS,
			Browser: g.config.Browser,
			Device:  g.config.Device,
		},
		Compress:       g.config.Compression.IsPayloadCompression(),
		LargeThreshold: g.config.LargeThreshold,
		Intents:        g.config.Intents,
		Presence:       presence,
		Shard:          &[2]int{g.ShardID(), g.ShardCount()},
		Capabilities:   g.config.Capabilities,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := g.sendInternal(ctx, conn, InternalCommandType, OpcodeIdentify, identify); err != nil {
		return err
	}

	g.setStatusOf(conn, StatusWaitingForReady)
	return nil
}

func (g *gatewayImpl) resume(conn transport, sessionID string, sequence int) error {
	g.setStatusOf(conn, StatusResuming)
	resume := MessageDataResume{
		Token:     g.token,
		SessionID: sessionID,
		Seq:       sequence,
	}
	g.config.Logger.Debug("sending Resume command")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := g.sendInternal(ctx, conn, InternalCommandType, OpcodeResume, resume); err != nil {
		return err
	}
	return nil
}

func (g *gatewayImpl) listen(heartbeatCtx context.Context, conn transport, ready func(error)) {
	defer g.config.Logger.Debug("exiting listen goroutine")

	// Ensure that we never leave this function without calling ready
	defer ready(nil)

	for {
		message, err := conn.ReceiveMessage()
		if err != nil {
			// these end the session, whether it was ready or still resuming
			var closeError *websocket.CloseError
			if errors.As(err, &closeError) {
				if closeCode := CloseEventCodeByCode(closeError.Code); closeCode == CloseEventCodeInvalidSeq || closeCode == CloseEventCodeSessionTimed {
					g.clearSession()
				}
			}

			g.statusMu.Lock()
			if g.status != StatusReady {
				g.statusMu.Unlock()
				ready(err)
				return
			}
			g.statusMu.Unlock()
			g.connMu.Lock()
			sameConn := g.conn == conn
			g.connMu.Unlock()

			// if sameConnection is false, it means the connection has been closed by the user, and we can just exit
			if !sameConn {
				return
			}

			reconnect := true
			if closeError != nil {
				closeCode := CloseEventCodeByCode(closeError.Code)
				reconnect = closeCode.Reconnect

				msg := "gateway close received"
				args := []any{
					slog.Bool("reconnect", reconnect),
					slog.Int("code", closeError.Code),
					slog.String("error", closeError.Text),
				}
				if reconnect {
					g.config.Logger.Warn(msg, args...)
				} else {
					g.config.Logger.Error(msg, args...)
				}
			} else if errors.Is(err, net.ErrClosed) {
				// we closed the connection ourselves. Don't try to reconnect here
				reconnect = false
			} else {
				g.config.Logger.Warn("failed to read next message from gateway", slog.Any("err", err))
			}

			// make sure the connection is properly closed
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			lifetime := g.closeWithCode(ctx, conn, websocket.CloseServiceRestart, "reconnecting")
			cancel()
			// replaced since the check above: the new connection isn't this one's to reconnect or report
			if lifetime == nil {
				return
			}
			if g.config.AutoReconnect && reconnect {
				go g.reconnect(lifetime)
			} else if g.config.CloseHandler != nil {
				go g.config.CloseHandler(g, err, reconnect)
			}

			return
		}
		if message == nil {
			// A decode failure while waiting for HELLO, READY, or RESUMED cannot be skipped.
			// Reconnecting would receive the same payload, so return the error and stop.
			if status := g.Status(); status == StatusWaitingForHello || status == StatusWaitingForReady || status == StatusResuming {
				ready(discord.ErrGatewayPayload)
				return
			}

			// No message (probably parsing error), just continue as the transport already logged it
			continue
		}

		switch message.Op {
		case OpcodeHello:
			interval := time.Duration(message.D.(MessageDataHello).HeartbeatInterval) * time.Millisecond
			g.heartbeatMu.Lock()
			g.heartbeatInterval = interval
			g.heartbeatMu.Unlock()
			go g.heartbeat(heartbeatCtx, conn, interval)

			if s := g.getSession(); s.canResume() {
				err = g.resume(conn, s.id, s.sequence)
			} else {
				err = g.identify(conn)
			}
			if err != nil {
				ready(err)
				return
			}

		case OpcodeDispatch:
			// set last sequence received
			g.sessionMu.Lock()
			g.session.sequence = message.S
			g.sessionMu.Unlock()

			eventData, ok := message.D.(EventData)
			if !ok && message.D != nil {
				g.config.Logger.Error("invalid message data received", slog.String("data", fmt.Sprintf("%T", message.D)))
				continue
			}

			if readyEvent, ok := eventData.(EventReady); ok {
				g.sessionMu.Lock()
				g.session.id = readyEvent.SessionID
				g.session.resumeURL = readyEvent.ResumeGatewayURL
				g.sessionMu.Unlock()
				g.config.Logger.Debug("successfully identified", slog.String("session_id", readyEvent.SessionID))
				g.setStatusOf(conn, StatusReady)
				ready(nil)
			} else if _, ok = eventData.(EventResumed); ok {
				if sessionID := g.SessionID(); sessionID != nil {
					g.config.Logger.Debug("successfully resumed", slog.String("session_id", *sessionID))
				}
				g.setStatusOf(conn, StatusReady)
				ready(nil)
			}

			// push message to the command manager
			if g.config.EnableRawEvents {
				g.eventHandlerFunc(g, EventTypeRaw, message.S, EventRaw{
					EventType: message.T,
					Payload:   bytes.NewReader(message.RawD),
				})
			}

			if unknownEvent, ok := eventData.(EventUnknown); ok {
				if g.config.Logger.Enabled(context.Background(), slog.LevelDebug) {
					g.config.Logger.Debug("unknown event received", slog.String("event", string(message.T)), slog.String("data", string(unknownEvent)))
				}
				continue
			}
			g.eventHandlerFunc(g, message.T, message.S, eventData)

		case OpcodeHeartbeat:
			g.sendHeartbeat(conn)

		case OpcodeReconnect:
			g.config.Logger.Debug("received reconnect")

			// We might receive a reconnect as the first opcode (even before HELLO)
			g.statusMu.Lock()
			if g.status != StatusReady {
				g.statusMu.Unlock()
				ready(errors.New("received reconnect"))
				return
			}
			g.statusMu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			lifetime := g.closeWithCode(ctx, conn, websocket.CloseServiceRestart, "received reconnect")
			cancel()
			if lifetime != nil {
				go g.reconnect(lifetime)
			}
			return

		case OpcodeInvalidSession:
			canResume := message.D.(MessageDataInvalidSession)

			code := websocket.CloseNormalClosure
			if canResume {
				code = websocket.CloseServiceRestart
			} else {
				g.clearSession()
			}

			g.config.Logger.Warn("received invalid session", slog.Bool("can_resume", bool(canResume)))

			g.statusMu.Lock()
			if g.status != StatusReady {
				g.statusMu.Unlock()
				ready(fmt.Errorf("invalid session"))
				return
			}
			g.statusMu.Unlock()

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			lifetime := g.closeWithCode(ctx, conn, code, "invalid session")
			cancel()
			if lifetime != nil {
				go g.reconnect(lifetime)
			}
			return

		case OpcodeHeartbeatACK:
			newHeartbeat := time.Now()
			g.heartbeatMu.Lock()
			lastHeartbeat := g.lastHeartbeatReceived
			g.lastHeartbeatReceived = newHeartbeat
			g.heartbeatMu.Unlock()
			g.eventHandlerFunc(g, EventTypeHeartbeatAck, message.S, EventHeartbeatAck{
				LastHeartbeat: lastHeartbeat,
				NewHeartbeat:  newHeartbeat,
			})

		default:
			g.config.Logger.Debug("unknown opcode received", slog.Int("opcode", int(message.Op)), slog.String("data", fmt.Sprintf("%s", message.D)))
		}
	}
}
