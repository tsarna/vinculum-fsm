package fsm

import (
	"context"
	"fmt"

	"github.com/zclconf/go-cty/cty"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// processEvent handles a single event: finds a matching transition, executes
// the hook sequence, updates state, and notifies watchers. Called only from
// the event processing goroutine, so no locking is needed for the dispatch
// logic itself -- only for state/storage mutations visible to readers.
func (inst *Instance) processEvent(ctx context.Context, evt Event) {
	def := inst.definition

	// An event already found unmatched by topic matching goes straight to
	// on_event, without a lookup by name; so does one no event definition names.
	var eventDef *EventDef
	if !evt.unmatched {
		eventDef = def.EventByName(evt.Name)
	}
	if eventDef == nil {
		inst.fireOnEvent(ctx, evt, false)
		return
	}

	currentState := inst.CurrentState()

	// A guard is a hook like any other, so its work and its errors belong in
	// the span of the event it decides: when one will run, the span starts
	// before matching. Otherwise it starts only once there is a hook to run.
	var span trace.Span
	defer func() {
		if span != nil {
			span.End()
		}
	}()
	if hasGuard(eventDef, currentState) {
		ctx, span = inst.startEventSpan(ctx, evt, currentState)
	}

	// Match a transition: explicit from-state first, then wildcard.
	tr := inst.matchTransition(ctx, eventDef, currentState)
	if tr == nil {
		// No transition matches -- fire on_event on the current state if present.
		inst.fireOnEvent(ctx, evt, span != nil)
		return
	}

	// Build the full hook context.
	hookCtx := &HookContext{
		Event:       evt.Name,
		EventValue:  evt.Value,
		EventFields: evt.Fields,
		OldState:    currentState,
		NewState:    tr.ToState,
		Topic:       evt.Topic,
		TopicParams: evt.TopicParams,
		Fsm:         inst.capsuleVal,
	}

	if span == nil {
		ctx, span = inst.startEventSpan(ctx, evt, currentState)
	}
	if span != nil {
		span.SetAttributes(attribute.String("fsm.new_state", tr.ToState))
	}

	oldStateDef := def.States[currentState]
	newStateDef := def.States[tr.ToState]

	// Hook sequence:
	// 1. on_exit of old state
	if oldStateDef != nil && oldStateDef.OnExit != nil {
		inst.callHook(ctx, hookCtx, "on_exit", oldStateDef.OnExit)
	}

	// 2. Transition action
	if tr.Action != nil {
		inst.callHook(ctx, hookCtx, "action", tr.Action)
	}

	// 3. Update current state (under write lock)
	inst.mu.Lock()
	inst.currentState = tr.ToState
	inst.mu.Unlock()
	inst.transitionCount.Add(1)

	// 4. on_entry of new state
	if newStateDef != nil && newStateDef.OnEntry != nil {
		inst.callHook(ctx, hookCtx, "on_entry", newStateDef.OnEntry)
	}

	// 5. Machine-level on_change
	if def.OnChange != nil {
		inst.callHook(ctx, hookCtx, "on_change", def.OnChange)
	}

	// 6. Notify watchers (after all locks released)
	inst.NotifyAll(ctx, inst, cty.StringVal(currentState), cty.StringVal(tr.ToState))
}

// matchTransition finds the first matching transition for the given event and
// current state. Explicit from-state matches are checked first (in declaration
// order), then wildcard transitions.
func (inst *Instance) matchTransition(ctx context.Context, eventDef *EventDef, currentState string) *TransitionDef {
	var wildcards []*TransitionDef

	for _, tr := range eventDef.Transitions {
		if tr.FromState == "*" {
			wildcards = append(wildcards, tr)
			continue
		}
		if tr.FromState == currentState {
			if inst.evaluateGuard(ctx, tr) {
				return tr
			}
		}
	}

	// Check wildcards after explicit matches.
	for _, tr := range wildcards {
		if inst.evaluateGuard(ctx, tr) {
			return tr
		}
	}

	return nil
}

// evaluateGuard checks a transition's guard function. Returns true if the
// guard is nil (no guard means always match) or if the guard returns true.
// The event's context is what a guard and the on_error behind it are evaluated
// under, like every other hook: it is what carries the caller's trace and auth,
// and what marks work the event loop is doing as its own, so that an on_error
// sending back to this machine is refused rather than deadlocking it.
func (inst *Instance) evaluateGuard(ctx context.Context, tr *TransitionDef) bool {
	if tr.Guard == nil {
		return true
	}

	// Build a minimal hook context for guard evaluation.
	hookCtx := &HookContext{
		Fsm: inst.capsuleVal,
	}

	result, err := tr.Guard(ctx, hookCtx)
	if err != nil {
		inst.handleHookError(ctx, hookCtx, "guard", err)
		return false
	}
	return result
}

// fireOnEvent calls the current state's on_event hook if it exists. Unless
// inSpan says the caller already started the event's span, it starts one for
// the hook.
func (inst *Instance) fireOnEvent(ctx context.Context, evt Event, inSpan bool) {
	currentState := inst.CurrentState()
	stateDef := inst.definition.States[currentState]
	if stateDef == nil || stateDef.OnEvent == nil {
		return
	}

	if !inSpan {
		var span trace.Span
		ctx, span = inst.startEventSpan(ctx, evt, currentState)
		if span != nil {
			defer span.End()
		}
	}
	if span := inst.ownedSpan(ctx); span != nil {
		span.SetAttributes(attribute.String("fsm.new_state", currentState))
	}

	hookCtx := &HookContext{
		Event:       evt.Name,
		EventValue:  evt.Value,
		EventFields: evt.Fields,
		Topic:       evt.Topic,
		TopicParams: evt.TopicParams,
		Fsm:         inst.capsuleVal,
		OldState:    currentState,
		NewState:    currentState,
	}
	inst.callHook(ctx, hookCtx, "on_event", stateDef.OnEvent)
}

// hasGuard reports whether matching eventDef in currentState will evaluate a
// guard.
func hasGuard(eventDef *EventDef, currentState string) bool {
	for _, tr := range eventDef.Transitions {
		if tr.Guard != nil && (tr.FromState == currentState || tr.FromState == "*") {
			return true
		}
	}
	return false
}

// ownedSpanKey keys the span this package started for the hooks it is
// running, so a hook error is recorded only there.
type ownedSpanKey struct{}

type ownedSpanValue struct {
	inst *Instance
	span trace.Span
}

// startEventSpan starts the span for the hooks one event runs, or returns a
// nil span if no tracer is configured.
func (inst *Instance) startEventSpan(ctx context.Context, evt Event, currentState string) (context.Context, trace.Span) {
	return inst.startSpan(ctx, evt.Name,
		attribute.String("fsm.event", evt.Name),
		attribute.String("fsm.old_state", currentState),
	)
}

// startSpan starts a span named fsm.<machine>/<name>, or returns a nil span if
// no tracer is configured.
//
// The FSM event loop processes events asynchronously relative to whatever
// enqueued them (bus delivery, reactive callback, direct EnqueueEvent caller).
// By the time we dequeue and process, the enqueuing caller's span has
// typically ended — so a child span would violate OTel's parent-before-child
// discipline. Instead, create a new root span with a Link back to the caller's
// span for causal correlation (matches vinculum-bus's deliverAsync pattern).
func (inst *Instance) startSpan(ctx context.Context, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	if inst.tracer == nil {
		return ctx, nil
	}
	link := trace.LinkFromContext(ctx)
	ctx, span := inst.tracer.Start(ctx, fmt.Sprintf("fsm.%s/%s", inst.name, name),
		trace.WithNewRoot(),
		trace.WithLinks(link),
		trace.WithAttributes(append([]attribute.KeyValue{attribute.String("fsm.name", inst.name)}, attrs...)...),
	)
	return context.WithValue(ctx, ownedSpanKey{}, ownedSpanValue{inst: inst, span: span}), span
}

// ownedSpan returns the span this instance started for the hooks ctx is
// running, or nil. The span in ctx is otherwise someone else's — the
// enqueuer's, or another machine's whose hook sent the event — and an error in
// this machine's hooks is not theirs to report.
func (inst *Instance) ownedSpan(ctx context.Context) trace.Span {
	v, ok := ctx.Value(ownedSpanKey{}).(ownedSpanValue)
	if !ok || v.inst != inst || trace.SpanFromContext(ctx) != v.span {
		return nil
	}
	return v.span
}

// callHook invokes a hook function and routes any error to the error handler.
func (inst *Instance) callHook(ctx context.Context, hookCtx *HookContext, hookName string, hook HookFunc) {
	if err := hook(ctx, hookCtx); err != nil {
		inst.handleHookError(ctx, hookCtx, hookName, err)
	}
}

// handleHookError routes a hook error to the on_error handler if configured,
// and records the error on the span this instance started for the hook, if any.
func (inst *Instance) handleHookError(ctx context.Context, hookCtx *HookContext, hookName string, err error) {
	if span := inst.ownedSpan(ctx); span != nil && span.IsRecording() {
		span.RecordError(err, trace.WithAttributes(attribute.String("fsm.hook", hookName)))
		span.SetStatus(codes.Error, err.Error())
	}

	if inst.definition.OnError == nil {
		return
	}
	errCtx := *hookCtx
	errCtx.Error = err.Error()
	errCtx.Hook = hookName
	// UserData is whatever the failing hook cached against the context copied
	// above, which had neither of the fields just set; a handler reusing it
	// would never see them.
	errCtx.UserData = nil
	inst.definition.OnError(ctx, &errCtx)
}
