package fsm

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"

	bus "github.com/tsarna/vinculum-bus"
	"go.opentelemetry.io/otel/attribute"
)

// Start launches the event processing goroutine, starts reactive expressions
// (wired by the config handler), and fires the initial state's on_init hook.
// The provided context is used for the processing goroutine's lifetime.
func (inst *Instance) Start(ctx context.Context) error {
	queueSize := inst.definition.QueueSize
	if queueSize <= 0 {
		queueSize = defaultQueueSize
	}

	// The mailbox is built with the init event already at its head and only
	// then published, so a producer racing Start is either refused, as before
	// Start, or queues behind on_init. queueSize is at least 1, so the send
	// cannot block. See tsarna/vinculum-fsm#25.
	inst.eventCh = make(chan Event, queueSize)
	inst.shutdownCh = make(chan Event, 1)
	inst.closedCh = make(chan struct{})
	inst.initCh = make(chan struct{})
	inst.pending.Add(1)
	inst.eventCh <- Event{Name: initEventName, internal: internalInit}

	// Counted before publication, so a Stop that sees started also waits for
	// the loop.
	var wg sync.WaitGroup
	inst.wg = &wg
	wg.Add(1)

	// Published before the loop starts, so on_init can send to its own machine.
	inst.started.Store(true)

	go func() {
		defer wg.Done()
		inst.eventLoop(ctx)
	}()

	// Wait for on_init to complete before returning, so callers know the
	// FSM is fully initialized.
	<-inst.initCh

	return nil
}

// Stop shuts down the FSM gracefully. If a shutdown_event is configured, it is
// injected via the priority channel, the loop ends once it has been processed,
// and whatever is still queued is abandoned — at most one queued event can run
// ahead of it. Without one, the loop runs out what is queued and then exits.
// Stop is idempotent -- calling it multiple times is safe, as is calling it
// on an instance that was never Started (e.g. config validation that builds
// then tears down without starting): the channels are nil until Start, so
// there is nothing to shut down.
func (inst *Instance) Stop() error {
	if !inst.stopped.CompareAndSwap(false, true) {
		return nil
	}
	// Never started -- Start is what creates eventCh/shutdownCh. Sending the
	// shutdown event or closing eventCh below would otherwise block (nil send)
	// or panic (close of nil channel).
	if !inst.started.Load() {
		return nil
	}
	if inst.definition.ShutdownEvent != "" {
		inst.shutdownCh <- Event{Name: inst.definition.ShutdownEvent}
	}
	// Release any producer blocked on a full mailbox, then wait out every send
	// still in flight. Each one holds sendMu for reading and, with closedCh
	// closed, none can stay blocked, so the write lock cannot deadlock. Once it
	// is taken, a producer sees stopped and refuses without touching eventCh,
	// so closing the mailbox can no longer race a send.
	close(inst.closedCh)
	inst.sendMu.Lock()
	inst.sendMu.Unlock()
	close(inst.eventCh)
	if inst.wg != nil {
		inst.wg.Wait()
	}
	// Discard what the loop did not reach — a shutdown event ends it early —
	// and take each off the count. A Stop racing Start can leave the init event
	// unread, and Start is waiting on it.
	for evt := range inst.eventCh {
		inst.pending.Add(-1)
		if evt.internal == internalInit {
			close(inst.initCh)
		}
	}
	return nil
}

// EnqueueEvent adds an event to the processing queue. If the queue is full,
// the call blocks until space is available — unless evt.Ctx is the context one
// of this instance's hooks is running under, in which case it returns
// ErrMailboxFull at once, because the goroutine that would wait is the one that
// makes room. A Go hook enqueueing onto its own instance must therefore pass
// the context it was given. Returns ErrInstanceStopped if the instance has been
// stopped. On any error the event is dropped.
func (inst *Instance) EnqueueEvent(evt Event) error {
	// Errors name the machine, because the caller that surfaces one — an action
	// that sent to a machine by name, a receiver settling a delivery — usually
	// cannot say which machine refused it.
	if !inst.started.Load() {
		return fmt.Errorf("fsm %q: %w", inst.name, ErrInstanceStopped)
	}

	// Held across the stopped check and the send, so that Stop, once it has
	// taken the write lock, knows nothing is left that could send onto the
	// mailbox it is about to close.
	inst.sendMu.RLock()
	defer inst.sendMu.RUnlock()
	if inst.stopped.Load() {
		return fmt.Errorf("fsm %q: %w", inst.name, ErrInstanceStopped)
	}

	// Counted before the send rather than after, so an event is never
	// unaccounted for: a blocked producer is work the process has taken on,
	// and between the send and an increment after it there would be a moment
	// where the mailbox holds an event nothing reports.
	inst.pending.Add(1)
	if err := inst.send(evt); err != nil {
		inst.pending.Add(-1)
		return fmt.Errorf("fsm %q: %w", inst.name, err)
	}
	return nil
}

// send puts evt on the mailbox, or reports ErrInstanceStopped if Stop begins
// while it waits for room. The caller holds sendMu for reading.
func (inst *Instance) send(evt Event) error {
	if inst.onOwnLoop(evt.Ctx) {
		select {
		case inst.eventCh <- evt:
			return nil
		case <-inst.closedCh:
			return ErrInstanceStopped
		default:
			return ErrMailboxFull
		}
	}
	select {
	case inst.eventCh <- evt:
		return nil
	case <-inst.closedCh:
		return ErrInstanceStopped
	}
}

// loopMark tags the context an event's hooks run under, so that an enqueue they
// cause — a hook's own send, or a watcher or reactive expression it sets off —
// can be told from one made anywhere else. The event loop is the only thing
// that empties the mailbox, so a producer running on it that waits for room
// waits forever.
//
// A context is the only identity there is to go on: Go has no goroutine ID. A
// context travels further than a goroutine, so the mark is narrower than the
// context carrying it. It names its instance, because a hook waiting on another
// machine's mailbox is ordinary backpressure; and it is cleared once the
// event's hooks have returned, because a context kept past then is no longer
// holding up the loop. While the hooks run, it also catches work a hook has
// handed to another goroutine — which is right when the hook is waiting on that
// work, and a refusal that waiting would have survived when it is not.
//
// Only the innermost mark is visible, since a nested one shadows it. That is
// what makes a mark from another instance harmless here, and it is also the
// limit of the scheme: if a hook of A were to drive B's loop synchronously and
// B's hook enqueued back onto A, A's mark would be hidden and that send would
// block while A's loop is parked. Nothing in vinculum can reach that — a send
// to another machine only enqueues — but an embedder calling into a second
// instance from a hook can.
type loopMark struct {
	inst *Instance
	done atomic.Bool
}

type loopMarkKey struct{}

// runOnLoop runs fn for evt under the context its hooks see: the caller's,
// without its cancellation (see eventLoop), and marked as this instance's loop
// for as long as fn runs.
func (inst *Instance) runOnLoop(base context.Context, evt Event, fn func(context.Context, Event)) {
	c := evt.Ctx
	if c == nil {
		c = base
	}
	mark := &loopMark{inst: inst}
	defer mark.done.Store(true)
	fn(context.WithValue(context.WithoutCancel(c), loopMarkKey{}, mark), evt)
}

// onOwnLoop reports whether ctx belongs to an event this instance is running.
func (inst *Instance) onOwnLoop(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	mark, _ := ctx.Value(loopMarkKey{}).(*loopMark)
	return mark != nil && mark.inst == inst && !mark.done.Load()
}

// processDelivered runs one event to completion and then settles whatever
// delivery carried it here.
//
// This is the instance's settle point, and it exists because the deferral
// declared by DefersDelivery is internal: nothing upstream may settle on
// OnEvent's return, and there is no downstream subscriber to settle instead.
// By the time processEvent returns, every hook for this event has run.
//
// It settles as handled, and that is honest rather than optimistic. A hook that
// fails is routed to the machine's own on_error handler and does not propagate
// (see callHook), so "the hooks ran" is the outcome the FSM has to report; a
// configuration that wants a hook failure to reach the broker says so with
// ack = "manual" and settles from the hook itself. Events with no settler on
// their context — most of them — cost one nil check here.
func (inst *Instance) processDelivered(ctx context.Context, evt Event) {
	// A panic must not leave the delivery unsettled, or the broker would hold
	// it until its lease lapsed with nothing anywhere saying why. Telling the
	// broker first changes what it hears, not what the process then does.
	defer func() {
		if r := recover(); r != nil {
			bus.SettleRefused(ctx, fmt.Sprintf("panic in fsm %s handling %s: %v", inst.Name(), evt.Name, r))
			panic(r)
		}
	}()

	inst.processEvent(ctx, evt)

	bus.SettleOnReturn(ctx, nil, nil)
}

// initEventName is the Name Start gives its init event. It is only a label: the
// loop dispatches on Event.internal, so a caller may send this name like any
// other.
const initEventName = "\x00__init__"

// eventLoop is the single goroutine that processes events sequentially.
// The shutdown channel has priority: after each event we check it before
// pulling the next regular event.
//
// Each event is processed under a context derived from evt.Ctx (the caller's
// context captured at enqueue time). context.WithoutCancel is applied so an
// upstream cancellation (e.g. an HTTP request completing before its enqueued
// event is dequeued) cannot interrupt hook processing. Values from the
// caller's context — trace spans, auth, etc. — are preserved. Events with a
// nil Ctx fall back to the eventLoop's own ctx. The context is also marked as
// this loop's — see loopMark.
func (inst *Instance) eventLoop(ctx context.Context) {
	for {
		select {
		case evt, ok := <-inst.eventCh:
			if !ok {
				// Stop sends the shutdown event before it closes the mailbox,
				// so a configured one is already waiting here. Both cases of
				// the outer select can be ready at once and either may be
				// chosen, so pick it up before leaving.
				select {
				case evt := <-inst.shutdownCh:
					inst.runOnLoop(ctx, evt, inst.processEvent)
				default:
				}
				return
			}
			inst.runOnLoop(ctx, evt, inst.runQueued)
			// After processing, give the shutdown channel priority
			// before pulling the next regular event.
			select {
			case evt := <-inst.shutdownCh:
				inst.runOnLoop(ctx, evt, inst.processEvent)
				return
			default:
			}

		case evt := <-inst.shutdownCh:
			inst.runOnLoop(ctx, evt, inst.processEvent)
			return
		}
	}
}

// runQueued dispatches one event taken off the mailbox, then drops it from the
// pending count once its hooks have run.
func (inst *Instance) runQueued(ctx context.Context, evt Event) {
	switch evt.internal {
	case internalInit:
		inst.processInit(ctx)
	case internalRestore:
		inst.applyRestore(ctx, evt.restore.state, evt.restore.storage)
	default:
		inst.processDelivered(ctx, evt)
	}

	inst.pending.Add(-1)

	// Start is waiting on the init event, and is released only after the drop
	// above, so it never wakes to a count still holding the event it waited for.
	if evt.internal == internalInit {
		close(inst.initCh)
	}
}

// processInit fires the initial state's on_init hook. runQueued releases Start
// once it returns.
func (inst *Instance) processInit(ctx context.Context) {
	initialState := inst.definition.States[inst.currentState]
	if initialState != nil && initialState.OnInit != nil {
		ctx, span := inst.startSpan(ctx, "on_init",
			attribute.String("fsm.new_state", inst.currentState),
		)
		if span != nil {
			defer span.End()
		}
		hookCtx := &HookContext{
			Fsm: inst.capsuleVal,
		}
		inst.callHook(ctx, hookCtx, "on_init", initialState.OnInit)
	}
}
