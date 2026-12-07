package bot

import (
	"log/slog"
	"slices"
	"sync"

	"github.com/disgoorg/disgo/gateway"
	"github.com/disgoorg/disgo/httpserver"
	"github.com/disgoorg/disgo/internal/xdebug"
)

var _ EventManager = (*eventManagerImpl)(nil)

// NewEventManager returns a new [EventManager] with the [EventManagerConfigOpt] values applied.
func NewEventManager(client *Client, opts ...EventManagerConfigOpt) EventManager {
	cfg := defaultEventManagerConfig()
	cfg.apply(opts)

	return &eventManagerImpl{
		client:             client,
		logger:             cfg.Logger,
		eventListeners:     cfg.EventListeners,
		asyncEventsEnabled: cfg.AsyncEventsEnabled,
		gatewayHandlers:    cfg.GatewayHandlers,
		httpServerHandler:  cfg.HTTPServerHandler,
	}
}

// EventManager lets you listen for specific events triggered by raw Gateway events.
type EventManager interface {
	// AddEventListeners adds one or more [EventListener] values to the [EventManager].
	AddEventListeners(eventListeners ...EventListener)

	// RemoveEventListeners removes one or more [EventListener] values from the [EventManager].
	RemoveEventListeners(eventListeners ...EventListener)

	// HandleGatewayEvent calls the correct [GatewayEventHandler] for the payload.
	HandleGatewayEvent(gateway gateway.Gateway, eventType gateway.EventType, sequenceNumber int, event gateway.EventData)

	// HandleHTTPEvent calls the [HTTPServerEventHandler] for the payload.
	HandleHTTPEvent(respondFunc httpserver.RespondFunc, event httpserver.EventInteractionCreate)

	// DispatchEvent dispatches a new [Event] to the [Client]'s [EventListener] values.
	DispatchEvent(event Event)
}

// EventListener is used to create new EventListener to listen to events.
type EventListener interface {
	// OnEvent is called for every [Event] dispatched by the [EventManager].
	OnEvent(event Event)
}

// NewListenerFunc returns a new [EventListener] for the given func(e E).
func NewListenerFunc[E Event](f func(e E)) EventListener {
	return &listenerFunc[E]{f: f}
}

type listenerFunc[E Event] struct {
	f func(e E)
}

func (l *listenerFunc[E]) OnEvent(e Event) {
	if event, ok := e.(E); ok {
		l.f(event)
	}
}

// NewListenerChan returns a new [EventListener] which sends events of type E to the given chan<- E.
func NewListenerChan[E Event](c chan<- E) EventListener {
	return &listenerChan[E]{c: c}
}

type listenerChan[E Event] struct {
	c chan<- E
}

func (l *listenerChan[E]) OnEvent(e Event) {
	if event, ok := e.(E); ok {
		l.c <- event
	}
}

// Event is the basic interface each event implements.
type Event interface {
	// Client returns the Client which received the event.
	Client() *Client
	// SequenceNumber returns the gateway sequence number of the event.
	SequenceNumber() int
}

// GatewayEventHandler is used to handle Gateway events ([Event]).
type GatewayEventHandler interface {
	// EventType returns the [gateway.EventType] this [GatewayEventHandler] handles.
	EventType() gateway.EventType
	// HandleGatewayEvent handles the given [gateway.EventData].
	HandleGatewayEvent(client *Client, sequenceNumber int, shardID int, event gateway.EventData)
}

// NewGatewayEventHandler returns a new [GatewayEventHandler] for the given [gateway.EventType] and handler func.
func NewGatewayEventHandler[T gateway.EventData](eventType gateway.EventType, handleFunc func(client *Client, sequenceNumber int, shardID int, event T)) GatewayEventHandler {
	return &genericGatewayEventHandler[T]{eventType: eventType, handleFunc: handleFunc}
}

type genericGatewayEventHandler[T gateway.EventData] struct {
	eventType  gateway.EventType
	handleFunc func(client *Client, sequenceNumber int, shardID int, event T)
}

func (h *genericGatewayEventHandler[T]) EventType() gateway.EventType {
	return h.eventType
}

func (h *genericGatewayEventHandler[T]) HandleGatewayEvent(client *Client, sequenceNumber int, shardID int, event gateway.EventData) {
	if e, ok := event.(T); ok {
		h.handleFunc(client, sequenceNumber, shardID, e)
	}
}

// HTTPServerEventHandler is used to handle HTTP events ([Event]).
type HTTPServerEventHandler interface {
	// HandleHTTPEvent handles the given [httpserver.EventInteractionCreate].
	HandleHTTPEvent(client *Client, respondFunc httpserver.RespondFunc, event httpserver.EventInteractionCreate)
}

type eventManagerImpl struct {
	client             *Client
	logger             *slog.Logger
	eventListenerMu    sync.Mutex
	eventListeners     []EventListener
	asyncEventsEnabled bool
	gatewayHandlers    map[gateway.EventType]GatewayEventHandler
	httpServerHandler  HTTPServerEventHandler
}

func (e *eventManagerImpl) HandleGatewayEvent(gateway gateway.Gateway, eventType gateway.EventType, sequenceNumber int, event gateway.EventData) {
	handler, ok := e.gatewayHandlers[eventType]
	if !ok {
		e.logger.Warn("no handler for Gateway event found", slog.Any("event_type", eventType))
		return
	}
	// a panic here runs on the gateway's read loop, which nothing above recovers: it would end the process
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("recovered from panic in gateway event handler", slog.Any("event_type", eventType), slog.Any("arg", r), slog.String("stack", string(xdebug.Stack(3))))
		}
	}()
	handler.HandleGatewayEvent(e.client, sequenceNumber, gateway.ShardID(), event)
}

func (e *eventManagerImpl) HandleHTTPEvent(respondFunc httpserver.RespondFunc, event httpserver.EventInteractionCreate) {
	e.httpServerHandler.HandleHTTPEvent(e.client, respondFunc, event)
}

func (e *eventManagerImpl) DispatchEvent(event Event) {
	e.eventListenerMu.Lock()
	// Add and RemoveEventListeners copy on write: the listeners read here stay as they are while they are called
	// outside the lock, which lets a listener add or remove listeners
	listeners := e.eventListeners
	async := e.asyncEventsEnabled
	e.eventListenerMu.Unlock()

	for _, listener := range listeners {
		if async {
			go e.dispatch(listener, event)
			continue
		}
		e.dispatch(listener, event)
	}
}

// dispatch calls the listener, recovering from its panic so the other listeners still get the event.
func (e *eventManagerImpl) dispatch(listener EventListener, event Event) {
	defer func() {
		if r := recover(); r != nil {
			e.logger.Error("recovered from panic in event listener", slog.Any("arg", r), slog.String("stack", string(xdebug.Stack(3))))
		}
	}()
	listener.OnEvent(event)
}

func (e *eventManagerImpl) AddEventListeners(listeners ...EventListener) {
	e.eventListenerMu.Lock()
	defer e.eventListenerMu.Unlock()
	e.eventListeners = append(slices.Clip(e.eventListeners), listeners...)
}

func (e *eventManagerImpl) RemoveEventListeners(listeners ...EventListener) {
	e.eventListenerMu.Lock()
	defer e.eventListenerMu.Unlock()
	for _, listener := range listeners {
		for i, l := range e.eventListeners {
			if l == listener {
				e.eventListeners = slices.Concat(e.eventListeners[:i], e.eventListeners[i+1:])
				break
			}
		}
	}
}
