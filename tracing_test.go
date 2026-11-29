package fsm

import (
	"context"
	"errors"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

// tracedInstance starts def with a recording tracer and returns, alongside
// it, a live span standing in for whatever enqueued the event: one that
// outlives the queue hop, so an error wrongly recorded on it would show.
func tracedInstance(t *testing.T, def *Definition, traced bool) (*Instance, *tracetest.SpanRecorder, context.Context, trace.Span) {
	t.Helper()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	inst := NewInstance("m", def)
	NewFsmCapsule(inst)
	if traced {
		inst.SetTracerProvider(tp)
	}
	callerCtx, caller := tp.Tracer("caller").Start(context.Background(), "caller")
	if err := inst.Start(callerCtx); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	t.Cleanup(func() { inst.Stop() })
	return inst, rec, callerCtx, caller
}

func spanNamed(rec *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	for _, s := range rec.Ended() {
		if s.Name() == name {
			return s
		}
	}
	return nil
}

func fsmSpanNames(rec *tracetest.SpanRecorder) []string {
	var names []string
	for _, s := range rec.Ended() {
		if s.Name() != "caller" {
			names = append(names, s.Name())
		}
	}
	return names
}

// hookErrorOn reports the fsm.hook of the error recorded on s, or "".
func hookErrorOn(s sdktrace.ReadOnlySpan) string {
	for _, ev := range s.Events() {
		if ev.Name != "exception" {
			continue
		}
		for _, a := range ev.Attributes {
			if a.Key == "fsm.hook" {
				return a.Value.AsString()
			}
		}
	}
	return ""
}

func attrOf(s sdktrace.ReadOnlySpan, key attribute.Key) (string, bool) {
	for _, a := range s.Attributes() {
		if a.Key == key {
			return a.Value.AsString(), true
		}
	}
	return "", false
}

// assertCallerUntouched ends the caller's span and checks no hook error was
// recorded on it.
func assertCallerUntouched(t *testing.T, rec *tracetest.SpanRecorder, caller trace.Span) {
	t.Helper()
	caller.End()
	s := spanNamed(rec, "caller")
	if s.Status().Code == codes.Error || hookErrorOn(s) != "" {
		t.Fatalf("hook error recorded on the enqueuer's span: status=%v events=%v", s.Status(), s.Events())
	}
}

func assertHookErrorOn(t *testing.T, rec *tracetest.SpanRecorder, name, hook string) sdktrace.ReadOnlySpan {
	t.Helper()
	s := spanNamed(rec, name)
	if s == nil {
		t.Fatalf("no span %q; got %v", name, fsmSpanNames(rec))
	}
	if got := hookErrorOn(s); got != hook {
		t.Fatalf("span %q: expected a %s error, got %q", name, hook, got)
	}
	if s.Status().Code != codes.Error {
		t.Fatalf("span %q: expected status Error, got %v", name, s.Status())
	}
	if s.Parent().IsValid() {
		t.Fatalf("span %q: expected a new root, got parent %v", name, s.Parent())
	}
	return s
}

var errHook = errors.New("hook failed")

func failing(context.Context, *HookContext) error { return errHook }

func TestTracing_GuardErrorRecordedOnFSMSpan(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle"})
	d.AddState(&StateDef{Name: "busy"})
	d.AddEvent(&EventDef{Name: "go", Transitions: []*TransitionDef{
		{FromState: "idle", ToState: "busy", Guard: func(context.Context, *HookContext) (bool, error) {
			return false, errHook
		}},
	}})
	var errorHookSpan trace.SpanContext
	d.OnError = func(ctx context.Context, _ *HookContext) {
		errorHookSpan = trace.SpanFromContext(ctx).SpanContext()
	}
	inst, rec, callerCtx, caller := tracedInstance(t, d, true)

	inst.EnqueueEvent(Event{Name: "go", Ctx: callerCtx})
	inst.Stop()

	s := assertHookErrorOn(t, rec, "fsm.m/go", "guard")
	if _, ok := attrOf(s, "fsm.new_state"); ok {
		t.Fatal("no transition was taken, but the span names a new state")
	}
	if errorHookSpan.SpanID() != s.SpanContext().SpanID() {
		t.Fatal("on_error behind a guard did not run under the FSM span")
	}
	assertCallerUntouched(t, rec, caller)
}

func TestTracing_GuardRunsInsideTheTransitionSpan(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle"})
	d.AddState(&StateDef{Name: "busy"})
	var guardSpan, actionSpan trace.SpanContext
	d.AddEvent(&EventDef{Name: "go", Transitions: []*TransitionDef{
		{FromState: "idle", ToState: "busy",
			Guard: func(ctx context.Context, _ *HookContext) (bool, error) {
				guardSpan = trace.SpanFromContext(ctx).SpanContext()
				return true, nil
			},
			Action: func(ctx context.Context, _ *HookContext) error {
				actionSpan = trace.SpanFromContext(ctx).SpanContext()
				return nil
			},
		},
	}})
	inst, rec, callerCtx, caller := tracedInstance(t, d, true)
	defer caller.End()

	inst.EnqueueEvent(Event{Name: "go", Ctx: callerCtx})
	inst.Stop()

	if names := fsmSpanNames(rec); len(names) != 1 || names[0] != "fsm.m/go" {
		t.Fatalf("expected one span fsm.m/go, got %v", names)
	}
	s := spanNamed(rec, "fsm.m/go")
	if got, _ := attrOf(s, "fsm.new_state"); got != "busy" {
		t.Fatalf("expected fsm.new_state=busy, got %q", got)
	}
	if guardSpan.SpanID() != s.SpanContext().SpanID() || actionSpan.SpanID() != s.SpanContext().SpanID() {
		t.Fatal("guard and action did not both run under the transition span")
	}
}

func TestTracing_OnEventErrorRecordedOnFSMSpan(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event string
	}{
		{"undefined event", "poke"},
		{"no matching transition", "go"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewDefinition("idle")
			d.AddState(&StateDef{Name: "idle", OnEvent: failing})
			d.AddState(&StateDef{Name: "busy"})
			d.AddEvent(&EventDef{Name: "go", Transitions: []*TransitionDef{
				{FromState: "busy", ToState: "idle"},
			}})
			inst, rec, callerCtx, caller := tracedInstance(t, d, true)

			inst.EnqueueEvent(Event{Name: tc.event, Ctx: callerCtx})
			inst.Stop()

			s := assertHookErrorOn(t, rec, "fsm.m/"+tc.event, "on_event")
			if got, _ := attrOf(s, "fsm.new_state"); got != "idle" {
				t.Fatalf("expected fsm.new_state=idle, got %q", got)
			}
			assertCallerUntouched(t, rec, caller)
		})
	}
}

func TestTracing_OnInitErrorRecordedOnFSMSpan(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle", OnInit: failing})
	inst, rec, _, caller := tracedInstance(t, d, true)
	inst.Stop()

	assertHookErrorOn(t, rec, "fsm.m/on_init", "on_init")
	assertCallerUntouched(t, rec, caller)
}

func TestTracing_NoSpanForAnEventThatRunsNoHook(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle"})
	d.AddState(&StateDef{Name: "busy"})
	d.AddEvent(&EventDef{Name: "go", Transitions: []*TransitionDef{
		{FromState: "busy", ToState: "idle"},
	}})
	inst, rec, callerCtx, caller := tracedInstance(t, d, true)
	defer caller.End()

	inst.EnqueueEvent(Event{Name: "go", Ctx: callerCtx})
	inst.EnqueueEvent(Event{Name: "poke", Ctx: callerCtx})
	inst.Stop()

	if names := fsmSpanNames(rec); len(names) != 0 {
		t.Fatalf("expected no FSM spans, got %v", names)
	}
}

func TestTracing_UntracedHookErrorNotRecordedOnEnqueuerSpan(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle", OnInit: failing, OnEvent: failing})
	d.AddState(&StateDef{Name: "busy"})
	d.AddEvent(&EventDef{Name: "go", Transitions: []*TransitionDef{
		{FromState: "idle", ToState: "busy", Guard: func(context.Context, *HookContext) (bool, error) {
			return false, errHook
		}},
	}})
	inst, rec, callerCtx, caller := tracedInstance(t, d, false)

	inst.EnqueueEvent(Event{Name: "go", Ctx: callerCtx})
	inst.EnqueueEvent(Event{Name: "poke", Ctx: callerCtx})
	inst.Stop()

	assertCallerUntouched(t, rec, caller)
}

// An event a hook of one machine sends to another carries the sender's span
// and its mark; an untraced receiver's hook error is still not the sender's to
// report.
func TestTracing_HookErrorNotRecordedOnAnotherMachinesSpan(t *testing.T) {
	recv := NewDefinition("idle")
	recv.AddState(&StateDef{Name: "idle", OnEvent: failing})
	// The receiver's on_error runs after its error is recorded; the sender's
	// action waits for it, so the sender's span is still live at that moment.
	handled := make(chan struct{})
	recv.OnError = func(context.Context, *HookContext) { close(handled) }
	receiver := NewInstance("receiver", recv)
	NewFsmCapsule(receiver)
	if err := receiver.Start(context.Background()); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	t.Cleanup(func() { receiver.Stop() })

	send := NewDefinition("idle")
	send.AddState(&StateDef{Name: "idle"})
	send.AddEvent(&EventDef{Name: "go", Transitions: []*TransitionDef{
		{FromState: "idle", ToState: "idle", Action: func(ctx context.Context, _ *HookContext) error {
			receiver.EnqueueEvent(Event{Name: "poke", Ctx: ctx})
			<-handled
			return nil
		}},
	}})
	sender, rec, callerCtx, caller := tracedInstance(t, send, true)
	defer caller.End()

	sender.EnqueueEvent(Event{Name: "go", Ctx: callerCtx})
	sender.Stop()
	receiver.Stop()

	s := spanNamed(rec, "fsm.m/go")
	if s == nil {
		t.Fatalf("no sender span; got %v", fsmSpanNames(rec))
	}
	if s.Status().Code == codes.Error || hookErrorOn(s) != "" {
		t.Fatalf("receiver's hook error recorded on the sender's span: %v", s.Events())
	}
}
