package incus

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lxc/incus/v7/shared/api"
)

// The Operation type represents an ongoing Incus operation (asynchronous processing).
type operation struct {
	api.Operation

	r            *ProtocolIncus
	listener     *EventListener
	handlerReady bool
	handlerLock  sync.Mutex
	handlers     []*EventTarget
	skipListener bool

	chActive     chan bool
	chActiveOnce sync.Once
}

// closeChActive closes the chActive channel exactly once.
func (op *operation) closeChActive() {
	op.chActiveOnce.Do(func() {
		close(op.chActive)
	})
}

// AddHandler adds a function to be called whenever an event is received.
func (op *operation) AddHandler(function func(api.Operation)) (*EventTarget, error) {
	if op.skipListener {
		return nil, errors.New("Cannot add handler, client operation does not support event listeners")
	}

	// Make sure we have a listener setup
	err := op.setupListener()
	if err != nil {
		return nil, err
	}

	// Make sure we're not racing with ourselves
	op.handlerLock.Lock()
	defer op.handlerLock.Unlock()

	// If we're done already, just return
	if op.StatusCode.IsFinal() {
		return nil, nil
	}

	// Wrap the function to filter unwanted messages
	wrapped := func(event api.Event) {
		op.handlerLock.Lock()

		newOp := api.Operation{}
		err := json.Unmarshal(event.Metadata, &newOp)
		if err != nil || newOp.ID != op.ID {
			op.handlerLock.Unlock()
			return
		}

		op.handlerLock.Unlock()

		function(newOp)
	}

	// Track the target so it survives listener reconnections.
	target := &EventTarget{
		function: wrapped,
		types:    []string{"operation"},
	}

	op.handlers = append(op.handlers, target)

	if op.listener != nil {
		op.listener.addTarget(target)
	}

	return target, nil
}

// Cancel will request that Incus cancels the operation (if supported).
func (op *operation) Cancel() error {
	return op.r.DeleteOperation(op.ID)
}

// Get returns the API operation struct.
func (op *operation) Get() api.Operation {
	return op.Operation
}

// connectSecretKeys are the operation metadata keys holding per-connection
// websocket secrets. The server returns them only in the synchronous create
// response and strips them from later renders (events and queries), so keep
// this in sync with the server's strip list.
var connectSecretKeys = []string{api.SecretNameControl, api.SecretNameFilesystem, api.SecretNameState, "fds"}

// applyUpdate replaces the tracked operation, preserving the per-connection
// websocket secrets delivered in the create response but absent from later renders.
func (op *operation) applyUpdate(newOp api.Operation) {
	for _, key := range connectSecretKeys {
		_, ok := newOp.Metadata[key]
		if ok {
			continue
		}

		value, ok := op.Metadata[key]
		if !ok {
			continue
		}

		if newOp.Metadata == nil {
			newOp.Metadata = map[string]any{}
		}

		newOp.Metadata[key] = value
	}

	op.Operation = newOp
}

// GetWebsocket returns a raw websocket connection from the operation.
func (op *operation) GetWebsocket(secret string) (*websocket.Conn, error) {
	return op.r.GetOperationWebsocket(op.ID, secret)
}

// RemoveHandler removes a function to be called whenever an event is received.
func (op *operation) RemoveHandler(target *EventTarget) error {
	if op.skipListener {
		return errors.New("Cannot remove handler, client operation does not support event listeners")
	}

	// Make sure we're not racing with ourselves
	op.handlerLock.Lock()
	defer op.handlerLock.Unlock()

	// Stop tracking the target.
	for i, entry := range op.handlers {
		if entry == target {
			op.handlers = slices.Delete(op.handlers, i, i+1)
			break
		}
	}

	// If the listener is gone, just return
	if op.listener == nil {
		return nil
	}

	return op.listener.RemoveHandler(target)
}

// Refresh pulls the current version of the operation and updates the struct.
func (op *operation) Refresh() error {
	// Get the current version of the operation
	newOp, _, err := op.r.GetOperation(op.ID)
	if err != nil {
		return err
	}

	// Update the operation struct
	op.applyUpdate(*newOp)

	return nil
}

// Wait lets you wait until the operation reaches a final state.
func (op *operation) Wait() error {
	return op.WaitContext(context.Background())
}

// WaitContext lets you wait until the operation reaches a final state with context.Context.
func (op *operation) WaitContext(ctx context.Context) error {
	if op.skipListener {
		// Round the timeout up so the wait context ends the wait rather than the server.
		timeout := -1
		deadline, ok := ctx.Deadline()
		if ok {
			timeout = int((time.Until(deadline) + time.Second - 1) / time.Second)
		}

		// Abort the request when either the wait or the client context ends.
		reqCtx, cancel := context.WithCancel(op.r.ctx)
		defer cancel()

		stop := context.AfterFunc(ctx, cancel)
		defer stop()

		opAPI, _, err := op.r.WithContext(reqCtx).GetOperationWait(op.ID, timeout)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return err
		}

		op.applyUpdate(*opAPI)

		// The server returns the current state once its own timeout is reached.
		if !opAPI.StatusCode.IsFinal() {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			return fmt.Errorf("Operation still %s after the wait timed out", opAPI.Status)
		}

		if opAPI.Err != "" {
			return errors.New(opAPI.Err)
		}

		return nil
	}

	op.handlerLock.Lock()
	// Check if not done already
	if op.StatusCode.IsFinal() {
		if op.Err != "" {
			op.handlerLock.Unlock()
			return errors.New(op.Err)
		}

		op.handlerLock.Unlock()
		return nil
	}

	op.handlerLock.Unlock()

	// Make sure we have a listener setup
	err := op.setupListener()
	if err != nil {
		return err
	}

	select {
	case <-ctx.Done():
		// Tear down the listener and unblock the monitor, the operation keeps running on the server.
		op.handlerLock.Lock()
		if op.listener != nil {
			op.listener.Disconnect()
			op.listener = nil
		}

		op.handlerLock.Unlock()

		op.closeChActive()

		return ctx.Err()
	case <-op.chActive:
	}

	// We're done, parse the result
	if op.Err != "" {
		return errors.New(op.Err)
	}

	return nil
}

// setupListener initiates an event listener for an operation and manages updates to the operation's state.
// It adds handlers to process events, monitors the listener for completion or errors,
// and triggers a manual refresh of the operation's state to prevent race conditions.
func (op *operation) setupListener() error {
	if op.skipListener {
		return errors.New("Cannot set up event listener, client operation does not support event listeners")
	}

	// Make sure we're not racing with ourselves
	op.handlerLock.Lock()
	defer op.handlerLock.Unlock()

	// We already have a listener setup
	if op.handlerReady {
		return nil
	}

	// Get a new listener
	if op.listener == nil {
		listener, err := op.r.GetEvents()
		if err != nil {
			return err
		}

		op.listener = listener
	}

	op.handlerReady = true

	// Setup the handler
	chReady := make(chan bool)
	_, err := op.listener.AddHandler([]string{"operation"}, func(event api.Event) {
		<-chReady

		// We don't want concurrency while processing events
		op.handlerLock.Lock()
		defer op.handlerLock.Unlock()

		// Check if we're done already (because of another event)
		if op.listener == nil {
			return
		}

		// Get an operation struct out of this data
		newOp := api.Operation{}
		err := json.Unmarshal(event.Metadata, &newOp)
		if err != nil || newOp.ID != op.ID {
			return
		}

		// Update the struct
		op.applyUpdate(newOp)

		// And check if we're done
		if op.StatusCode.IsFinal() {
			op.listener.Disconnect()
			op.listener = nil
			op.closeChActive()
			return
		}
	})
	if err != nil {
		op.listener.Disconnect()
		op.listener = nil
		op.handlerReady = false
		close(chReady)

		return err
	}

	// Re-register any user handlers (needed after a reconnection).
	for _, target := range op.handlers {
		op.listener.addTarget(target)
	}

	// Monitor event listener
	listener := op.listener
	go func() {
		<-chReady

		// We don't want concurrency while accessing the listener
		op.handlerLock.Lock()

		// Check if we're done already (because of another event)
		if op.listener != listener {
			op.handlerLock.Unlock()
			return
		}

		op.handlerLock.Unlock()

		// Wait for the listener or operation to be done
		select {
		case <-listener.ctx.Done():
		case <-op.chActive:
			return
		}

		op.handlerLock.Lock()

		// Check if the operation is done or moved to another listener.
		if op.listener != listener {
			op.handlerLock.Unlock()
			return
		}

		// A deliberate disconnection, don't try to reconnect.
		if listener.err == nil {
			op.Err = "Lost connection to the event listener"
			op.listener = nil
			op.closeChActive()
			op.handlerLock.Unlock()

			return
		}

		// Websocket operations can't be resumed as their data connections are gone too.
		if op.Class == api.OperationClassWebsocket {
			op.Err = fmt.Sprintf("Lost connection to the event listener: %v", listener.err)
			op.listener = nil
			op.closeChActive()
			op.handlerLock.Unlock()

			return
		}

		// The connection failed, get ready for a reconnection attempt.
		op.listener = nil
		op.handlerReady = false
		op.handlerLock.Unlock()

		// Attempt to reconnect, giving up after 30 seconds of continuous failure.
		deadline := time.Now().Add(30 * time.Second)
		for time.Now().Before(deadline) {
			err := op.setupListener()
			if err == nil {
				return
			}

			// The server is reachable but the operation is gone.
			if api.StatusErrorCheck(err, http.StatusNotFound) {
				break
			}

			// Give up if the client itself disconnected.
			if op.r.ctxConnected.Err() != nil {
				break
			}

			// Fall back to polling the operation in case events remain unavailable.
			op.handlerLock.Lock()
			err = op.Refresh()
			if err == nil {
				// The operation is still reachable, keep trying.
				deadline = time.Now().Add(30 * time.Second)

				if op.StatusCode.IsFinal() {
					op.closeChActive()
					op.handlerLock.Unlock()

					return
				}
			}

			op.handlerLock.Unlock()

			time.Sleep(2 * time.Second)
		}

		// Reconnection failed, report the original error.
		op.handlerLock.Lock()
		if !op.handlerReady {
			op.Err = fmt.Sprintf("Lost connection to the event listener and failed to reconnect: %v", listener.err)
			op.closeChActive()
		}

		op.handlerLock.Unlock()
	}()

	// And do a manual refresh to avoid races
	err = op.Refresh()
	if err != nil {
		op.listener.Disconnect()
		op.listener = nil
		op.handlerReady = false
		close(chReady)

		return err
	}

	// Check if not done already
	if op.StatusCode.IsFinal() {
		op.listener.Disconnect()
		op.listener = nil
		op.closeChActive()
		close(chReady)

		if op.Err != "" {
			return errors.New(op.Err)
		}

		return nil
	}

	// Start processing background updates
	close(chReady)

	return nil
}

// The remoteOperation type represents an ongoing Incus operation between two servers.
type remoteOperation struct {
	targetOp Operation

	handlers    []func(api.Operation)
	handlerLock sync.Mutex

	chDone chan bool
	chPost chan bool
	err    error
}

// AddHandler adds a function to be called whenever an event is received.
func (op *remoteOperation) AddHandler(function func(api.Operation)) (*EventTarget, error) {
	var err error
	var target *EventTarget

	op.handlerLock.Lock()
	defer op.handlerLock.Unlock()

	// Attach to the existing target operation
	if op.targetOp != nil {
		target, err = op.targetOp.AddHandler(function)
		if err != nil {
			return nil, err
		}
	} else {
		// Generate a mock EventTarget
		target = &EventTarget{
			function: func(api.Event) { function(api.Operation{}) },
			types:    []string{"operation"},
		}
	}

	// Add the handler to our list
	op.handlers = append(op.handlers, function)

	return target, nil
}

// CancelTarget attempts to cancel the target operation.
func (op *remoteOperation) CancelTarget() error {
	if op.targetOp == nil {
		return errors.New("No associated target operation")
	}

	return op.targetOp.Cancel()
}

// GetTarget returns the target operation.
func (op *remoteOperation) GetTarget() (*api.Operation, error) {
	if op.targetOp == nil {
		return nil, errors.New("No associated target operation")
	}

	opAPI := op.targetOp.Get()
	return &opAPI, nil
}

// Wait lets you wait until the operation reaches a final state.
func (op *remoteOperation) Wait() error {
	<-op.chDone

	if op.chPost != nil {
		<-op.chPost
	}

	return op.err
}
