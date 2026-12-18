package events

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	"github.com/lxc/incus/v7/shared/api"
	"github.com/lxc/incus/v7/shared/cancel"
	"github.com/lxc/incus/v7/shared/logger"
)

// eventQueueSize is how many events may be pending delivery to a listener before it gets dropped.
const eventQueueSize = 1000

// eventQueueMaxBytes is how much event data may be pending delivery to a listener before it gets dropped.
const eventQueueMaxBytes = 64 * 1024 * 1024

// EventHandler called when the connection receives an event from the client.
type EventHandler func(event api.Event)

// serverCommon represents an instance of a common event server.
type serverCommon struct {
	debug   bool
	verbose bool
	lock    sync.Mutex
}

// listenerCommon describes a common event listener.
type listenerCommon struct {
	EventListenerConnection

	messageTypes []string
	done         *cancel.Canceller
	id           string
	lock         sync.Mutex
	recvFunc     EventHandler
	writeQueue   chan api.Event
	writeBytes   atomic.Int64
}

func (e *listenerCommon) start() {
	logger.Debug("Event listener server handler started", logger.Ctx{"id": e.id, "local": e.LocalAddr(), "remote": e.RemoteAddr()})

	go e.writer()

	e.Reader(e.done.Context, e.recvFunc)
	e.Close()
}

// enqueue queues an event for delivery, failing if the listener is too far behind.
func (e *listenerCommon) enqueue(event api.Event) error {
	size := int64(len(event.Metadata))
	pending := e.writeBytes.Add(size)

	// The internal listener is read by the daemon itself and doesn't reconnect.
	_, internal := e.EventListenerConnection.(*simpleListenerConnection)

	// A listener with nothing else pending always gets the event, whatever its size.
	if !internal && pending > eventQueueMaxBytes && pending > size {
		e.writeBytes.Add(-size)
		return errors.New("Event queue is full")
	}

	select {
	case e.writeQueue <- event:
		return nil
	default:
		e.writeBytes.Add(-size)
		return errors.New("Event queue is full")
	}
}

// writer delivers queued events one at a time so listeners see them in the order they were generated.
func (e *listenerCommon) writer() {
	for {
		select {
		case <-e.done.Done():
			return
		case event := <-e.writeQueue:
			err := e.WriteJSON(event)
			e.writeBytes.Add(-int64(len(event.Metadata)))
			if err != nil {
				e.Close()
				return
			}
		}
	}
}

// IsClosed returns true if the listener is closed.
func (e *listenerCommon) IsClosed() bool {
	return e.done.Err() != nil
}

// ID returns the listener ID.
func (e *listenerCommon) ID() string {
	return e.id
}

// Wait waits for a message on its active channel or the context is cancelled, then returns.
func (e *listenerCommon) Wait(ctx context.Context) {
	select {
	case <-ctx.Done():
	case <-e.done.Done():
	}
}

// Close Disconnects the listener.
func (e *listenerCommon) Close() {
	e.lock.Lock()

	if e.IsClosed() {
		e.lock.Unlock()
		return
	}

	_ = e.EventListenerConnection.Close()
	e.done.Cancel()
	e.lock.Unlock()

	// Log outside of the lock, log entries are broadcast as events and may close other listeners.
	logger.Debug("Event listener server handler stopped", logger.Ctx{"listener": e.ID(), "local": e.LocalAddr(), "remote": e.RemoteAddr()})
}
