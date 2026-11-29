package fsm

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestLifecycle_OnInitFires(t *testing.T) {
	rec := &hookRecorder{}
	d := NewDefinition("idle")
	d.AddState(&StateDef{
		Name:   "idle",
		OnInit: rec.record("idle:on_init"),
	})
	d.AddState(&StateDef{Name: "active"})
	d.AddEvent(&EventDef{
		Name:        "go",
		Transitions: []*TransitionDef{{FromState: "idle", ToState: "active"}},
	})

	inst := startInstance(t, "test", d)
	inst.Stop()

	calls := rec.getCalls()
	if len(calls) != 1 || calls[0] != "idle:on_init" {
		t.Fatalf("expected on_init to fire, got: %v", calls)
	}
}

func TestLifecycle_OnInitOnlyOnInitialState(t *testing.T) {
	rec := &hookRecorder{}
	d := NewDefinition("idle")
	d.AddState(&StateDef{
		Name:   "idle",
		OnInit: rec.record("idle:on_init"),
	})
	d.AddState(&StateDef{
		Name:   "active",
		OnInit: rec.record("active:on_init"), // should NOT fire
	})
	d.AddEvent(&EventDef{
		Name:        "go",
		Transitions: []*TransitionDef{{FromState: "idle", ToState: "active"}},
	})

	inst := startInstance(t, "test", d)
	inst.EnqueueEvent(Event{Name: "go"})
	inst.Stop()

	calls := rec.getCalls()
	for _, c := range calls {
		if c == "active:on_init" {
			t.Fatal("on_init should not fire on non-initial state")
		}
	}
}

func TestLifecycle_ShutdownEvent(t *testing.T) {
	rec := &hookRecorder{}
	d := NewDefinition("running")
	d.AddState(&StateDef{Name: "running"})
	d.AddState(&StateDef{
		Name:    "stopped",
		OnEntry: rec.record("stopped:on_entry"),
	})
	d.ShutdownEvent = "shutdown"
	d.AddEvent(&EventDef{
		Name: "shutdown",
		Transitions: []*TransitionDef{
			{FromState: "*", ToState: "stopped"},
		},
	})

	inst := startInstance(t, "test", d)
	inst.Stop() // triggers shutdown event

	if got := inst.CurrentState(); got != "stopped" {
		t.Fatalf("expected 'stopped' after shutdown, got %q", got)
	}

	calls := rec.getCalls()
	found := false
	for _, c := range calls {
		if c == "stopped:on_entry" {
			found = true
		}
	}
	if !found {
		t.Fatal("expected stopped:on_entry to fire during shutdown")
	}
}

func TestLifecycle_ShutdownEventPriority(t *testing.T) {
	// Fill the event queue, then stop. The shutdown event should be processed
	// before the remaining queued events are discarded.
	d := NewDefinition("running")
	d.AddState(&StateDef{Name: "running"})
	d.AddState(&StateDef{Name: "other"})
	d.AddState(&StateDef{Name: "stopped"})
	d.ShutdownEvent = "shutdown"
	d.QueueSize = 128

	d.AddEvent(&EventDef{
		Name: "noop",
		Transitions: []*TransitionDef{
			{FromState: "running", ToState: "other"},
			{FromState: "other", ToState: "running"},
		},
	})
	d.AddEvent(&EventDef{
		Name: "shutdown",
		Transitions: []*TransitionDef{
			{FromState: "*", ToState: "stopped"},
		},
	})

	inst := NewInstance("test", d)
	NewFsmCapsule(inst)
	inst.Start(context.Background())

	// Flood the queue.
	for i := 0; i < 50; i++ {
		inst.EnqueueEvent(Event{Name: "noop"})
	}

	inst.Stop()

	if got := inst.CurrentState(); got != "stopped" {
		t.Fatalf("expected 'stopped' (shutdown should take priority), got %q", got)
	}
}

// When Stop lands while the loop is between its post-event priority check and
// its outer select, the loop finds the mailbox closed and the shutdown event
// waiting at once, and select picks either (tsarna/vinculum-fsm#24). The loop
// is run here from exactly that state; each round takes the closed-mailbox
// case half the time, so a loop that returned there without the shutdown event
// would fail all but 2^-64 of the time.
func TestLifecycle_ShutdownEventWithMailboxClosed(t *testing.T) {
	for round := 0; round < 64; round++ {
		d := NewDefinition("running")
		d.AddState(&StateDef{Name: "running"})
		d.AddState(&StateDef{Name: "stopped"})
		d.ShutdownEvent = "shutdown"
		d.AddEvent(&EventDef{
			Name:        "shutdown",
			Transitions: []*TransitionDef{{FromState: "*", ToState: "stopped"}},
		})
		inst := NewInstance("test", d)
		NewFsmCapsule(inst)

		inst.eventCh = make(chan Event, 1)
		inst.shutdownCh = make(chan Event, 1)
		inst.shutdownCh <- Event{Name: d.ShutdownEvent}
		close(inst.eventCh)
		inst.eventLoop(context.Background())

		if got := inst.CurrentState(); got != "stopped" {
			t.Fatalf("round %d: the loop left without running the shutdown event; state is %q",
				round, got)
		}
	}
}

func TestLifecycle_StopWithoutShutdownEvent(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle"})
	d.AddEvent(&EventDef{
		Name:        "go",
		Transitions: []*TransitionDef{{FromState: "idle", ToState: "idle"}},
	})

	inst := startInstance(t, "test", d)
	// Stop without a shutdown_event configured -- should exit cleanly.
	if err := inst.Stop(); err != nil {
		t.Fatalf("Stop() error: %v", err)
	}
}

func TestLifecycle_StopBeforeStart(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle"})

	// Build an instance but never Start it (eventCh/shutdownCh stay nil).
	// This is what config validation does: build, then tear down. Stop must
	// be a safe no-op, not panic on close of a nil channel.
	inst := NewInstance("test", d)
	if err := inst.Stop(); err != nil {
		t.Fatalf("Stop() before Start error: %v", err)
	}
	// Idempotent: a second Stop is also safe.
	if err := inst.Stop(); err != nil {
		t.Fatalf("second Stop() error: %v", err)
	}
}

func TestLifecycle_StopBeforeStartWithShutdownEvent(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle"})
	d.AddState(&StateDef{Name: "off"})
	d.AddEvent(&EventDef{
		Name:        "shutdown",
		Transitions: []*TransitionDef{{FromState: "idle", ToState: "off"}},
	})
	d.ShutdownEvent = "shutdown"

	// With a shutdown_event configured, the unguarded path would send on a
	// nil shutdownCh and block forever. Stop-before-Start must still return
	// promptly. Run in a goroutine and assert it completes.
	inst := NewInstance("test", d)
	done := make(chan struct{})
	go func() { inst.Stop(); close(done) }()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() before Start with shutdown_event blocked (nil channel send)")
	}
}

// A producer racing Start is either refused or finds the init event already at
// the head of the mailbox, so nothing runs before on_init. The producer only
// needs the mailbox to exist to send onto it, so this also catches an
// unsynchronised publication of it under -race. See tsarna/vinculum-fsm#25.
func TestLifecycle_AnEventRacingStartRunsAfterOnInit(t *testing.T) {
	for round := 0; round < 200; round++ {
		var initDone, ranEarly atomic.Bool

		d := NewDefinition("idle")
		d.AddState(&StateDef{
			Name: "idle",
			OnInit: func(context.Context, *HookContext) error {
				initDone.Store(true)
				return nil
			},
		})
		d.AddEvent(&EventDef{
			Name: "work",
			Transitions: []*TransitionDef{{
				FromState: "idle",
				ToState:   "idle",
				Action: func(context.Context, *HookContext) error {
					if !initDone.Load() {
						ranEarly.Store(true)
					}
					return nil
				},
			}},
		})
		inst := NewInstance("test", d)
		NewFsmCapsule(inst)

		sent := make(chan struct{})
		go func() {
			defer close(sent)
			for inst.EnqueueEvent(Event{Name: "work"}) != nil {
			}
		}()
		if err := inst.Start(context.Background()); err != nil {
			t.Fatalf("Start() error: %v", err)
		}
		<-sent
		if err := inst.Stop(); err != nil {
			t.Fatalf("Stop() error: %v", err)
		}
		if ranEarly.Load() {
			t.Fatalf("round %d: an event enqueued during Start ran before on_init", round)
		}
	}
}

// on_init runs with the mailbox already open, so it can send to its own
// machine.
func TestLifecycle_OnInitCanEnqueueOntoItsOwnMachine(t *testing.T) {
	d := NewDefinition("idle")
	d.AddState(&StateDef{Name: "idle"})
	d.AddState(&StateDef{Name: "ready"})
	d.AddEvent(&EventDef{
		Name:        "ready",
		Transitions: []*TransitionDef{{FromState: "idle", ToState: "ready"}},
	})
	inst := NewInstance("test", d)
	initErr := make(chan error, 1)
	d.States["idle"].OnInit = func(ctx context.Context, _ *HookContext) error {
		initErr <- inst.EnqueueEvent(Event{Name: "ready", Ctx: ctx})
		return nil
	}
	NewFsmCapsule(inst)
	if err := inst.Start(context.Background()); err != nil {
		t.Fatalf("Start() error: %v", err)
	}
	t.Cleanup(func() { inst.Stop() })

	if err := <-initErr; err != nil {
		t.Fatalf("on_init could not send to its own machine: %v", err)
	}
	waitFor(t, func() bool { return inst.CurrentState() == "ready" }, "the event on_init sent to run")
}

// A Stop racing Start does not leave Start waiting for an on_init that will
// never run, with or without a shutdown_event.
func TestLifecycle_StopRacingStartLetsStartReturn(t *testing.T) {
	for _, shutdown := range []string{"", "shutdown"} {
		for round := 0; round < 200; round++ {
			d := NewDefinition("idle")
			d.AddState(&StateDef{Name: "idle"})
			if shutdown != "" {
				d.ShutdownEvent = shutdown
				d.AddEvent(&EventDef{
					Name:        shutdown,
					Transitions: []*TransitionDef{{FromState: "*", ToState: "idle"}},
				})
			}
			inst := NewInstance("test", d)
			NewFsmCapsule(inst)

			started := make(chan error, 1)
			go func() { started <- inst.Start(context.Background()) }()
			for !inst.started.Load() {
			}
			if err := inst.Stop(); err != nil {
				t.Fatalf("Stop() error: %v", err)
			}
			select {
			case err := <-started:
				if err != nil {
					t.Fatalf("Start() error: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("shutdown_event %q, round %d: Start never returned after a racing Stop",
					shutdown, round)
			}
		}
	}
}
