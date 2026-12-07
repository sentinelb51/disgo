package bot

import (
	"bytes"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/disgoorg/disgo/gateway"
)

func TestDispatchEventListenerPanic(t *testing.T) {
	var received bool
	client := &Client{}
	client.EventManager = NewEventManager(client,
		WithEventManagerLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
		WithListenerFunc(func(*testEvent) { panic("listener failed") }),
		WithListenerFunc(func(*testEvent) { received = true }),
	)

	client.EventManager.DispatchEvent(&testEvent{})
	if !received {
		t.Error("a listener's panic kept the event from the next listener")
	}
}

func TestHandleGatewayEventHandlerPanic(t *testing.T) {
	var logged bytes.Buffer
	client := &Client{}
	client.EventManager = NewEventManager(client,
		WithEventManagerLogger(slog.New(slog.NewTextHandler(&logged, nil))),
		WithGatewayHandlers(map[gateway.EventType]GatewayEventHandler{
			gateway.EventTypeGuildCreate: NewGatewayEventHandler(gateway.EventTypeGuildCreate, func(*Client, int, int, gateway.EventGuildCreate) {
				panic("handler failed")
			}),
		}),
	)

	// a panic here would end the gateway's read loop, and with it the process
	client.EventManager.HandleGatewayEvent(gateway.New("token", nil), gateway.EventTypeGuildCreate, 1, gateway.EventGuildCreate{})
	if !strings.Contains(logged.String(), "handler failed") {
		t.Errorf("the panic wasn't logged: %q", logged.String())
	}
}

func BenchmarkDispatchEvent(b *testing.B) {
	manager := NewEventManager(nil,
		WithListenerFunc(func(*testEvent) {}),
		WithListenerFunc(func(*testEvent) {}),
		WithListenerFunc(func(*testEvent) {}),
	)
	event := &testEvent{}

	b.ReportAllocs()
	for b.Loop() {
		manager.DispatchEvent(event)
	}
}

// A listener removing another mid-dispatch leaves that dispatch's listeners as they were when it began: each later
// one gets the event once
func TestDispatchEventListenerRemovesAnother(t *testing.T) {
	manager := NewEventManager(nil)
	var second, third int
	secondListener := NewListenerFunc(func(*testEvent) { second++ })
	manager.AddEventListeners(
		NewListenerFunc(func(*testEvent) { manager.RemoveEventListeners(secondListener) }),
		secondListener,
		NewListenerFunc(func(*testEvent) { third++ }),
	)

	manager.DispatchEvent(&testEvent{})
	if second != 1 || third != 1 {
		t.Fatalf("listeners after the removing one got the event %d and %d times, want 1 and 1", second, third)
	}

	manager.DispatchEvent(&testEvent{})
	if second != 1 || third != 2 {
		t.Fatalf("after removal: %d and %d, want 1 and 2", second, third)
	}
}
