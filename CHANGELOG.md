# Changelog

All notable changes to this project will be documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.10.0] - 2026-11-29

### Fixed

- **`Stop` no longer closes the mailbox under a producer still sending on it**
  (#22). Closing the channel concurrently with a send was a data race, which
  `go test -race` reported, and a host reaches it in an ordinary shutdown: a
  bus still dispatching, a timer, or another machine's hook can all be inside
  `EnqueueEvent` while the machine is stopped. `Stop` now first releases any
  producer blocked on a full mailbox, which gets `ErrInstanceStopped`, then
  waits for every send in flight to finish before closing the mailbox. Accepted
  events are handled as before: without a `shutdown_event` they all run before
  `Stop` returns, and with one, whatever is still queued is discarded.
  `QueueDepth` reads zero once `Stop` returns.

- **`Stop` no longer occasionally skips the `shutdown_event`** (#24). When
  `Stop` arrived while the event loop was between handling one event and
  waiting for the next, the loop could find the mailbox closed and the shutdown
  event waiting at the same moment, and half the time it took the closed
  mailbox and returned without running the shutdown event or reporting that it
  had not. The loop now runs a waiting shutdown event before it leaves on a
  closed mailbox, so a machine with a `shutdown_event` always reaches it.

- **An event sent while `Start` is running no longer runs before `on_init`**
  (#25). `Start` published the mailbox before putting the init event on it, so
  a producer that got in between — in vinculum, a bus already dispatching to
  the machine as it starts — had its event handled ahead of `on_init`. The
  publication was also unsynchronised, a data race `go test -race` reported.
  `Start` now builds the mailbox with the init event already at its head and
  publishes it atomically, so a racing producer is either refused with
  `ErrInstanceStopped`, as before `Start`, or queues behind `on_init`. A `Stop`
  that races `Start` no longer leaves `Start` waiting forever.

- **A hook error outside a transition is no longer recorded on the enqueuer's
  span** (#26). A guard, the `on_error` behind it, `on_event`, and `on_init` ran
  without a span of the FSM's own, so their errors were recorded on whatever
  span the event's sender had, in an unrelated trace: an HTTP request's span,
  say, marked failed because a machine it fed rejected an event some time
  later. With a tracer configured, every event that runs a hook now gets an
  FSM span, `fsm.<machine>/<event>` (`fsm.<machine>/on_init` for `on_init`),
  and its hook errors are recorded there. A guard now runs inside the span of
  the transition it decides, and `fsm.new_state` is set only once a transition
  is taken (to the unchanged state when `on_event` runs instead). An event
  that runs no hook still gets no span. Without a tracer, hook errors are no
  longer recorded on any span.

## [0.9.0] - 2026-11-27

### Changed

- **Depends on `github.com/tsarna/ctyx` instead of `rich-cty-types` and
  `go2cty2go`**, which were merged into that module along with seven sibling
  packages. `richcty` is now `github.com/tsarna/ctyx/richcty` and `go2cty2go` is
  `github.com/tsarna/ctyx/go2cty2go`; the packages, their contents and this
  module's own API are unchanged.

  This is a minor rather than a patch bump because the change is not internal:
  `*Instance` embeds `richcty.WatchableMixin` to satisfy `richcty.Watchable`,
  and `Watchable`/`Watcher` name each other, so a consumer asserting the
  interface must be on the same copy of the package. Mixing a v0.8.0 fsm with a
  consumer already on `ctyx/richcty` compiles cleanly and then fails at runtime
  with `value of type fsm is not watchable`, so consumers must move in step.

## [0.8.0] - 2026-09-13

### Changed

- **`Instance.EnqueueEvent` returns an `error` instead of a `bool`**:
  `ErrInstanceStopped` where it used to return `false`, or the new
  `ErrMailboxFull` (below), each wrapped in an error naming the instance that
  refused, since the caller that surfaces one usually cannot say which machine
  it was. Match them with `errors.Is`. `OnEvent` returns the same errors.

- **A guard, and the `on_error` a failing guard routes to, are evaluated under
  the event's context** rather than `context.Background()`. They now see what
  every other hook sees — the caller's trace, auth and baggage — and an
  `on_error` that sends back to its own machine is refused rather than
  deadlocking it, as it already was from every other hook.

### Fixed

- **A hook sending onto its own instance's full mailbox no longer deadlocks
  the machine.** `EnqueueEvent` waits for room, and when the sender is one of
  the machine's own hooks, the goroutine waiting is the event loop — the only
  thing that makes room — so nothing further was processed until `Stop`. An
  enqueue made on the machine's own event loop now fails with `ErrMailboxFull`
  when the mailbox is full instead of waiting. This covers a hook's own send or
  snapshot restore, and anything a hook sets off: a watcher, a reactive
  expression. Everyone else still waits for room as before, including a hook
  sending to a different machine (tsarna/vinculum-fsm#23).

  The loop is recognised by a mark on the context its hooks run under, since Go
  offers no goroutine identity. Two things follow. A Go hook enqueueing onto its
  own instance must pass the context it was given, or it is indistinguishable
  from an outside producer and still deadlocks. And a context outlives the hook
  it was made for: work a hook hands to another goroutine, such as an
  asynchronous delivery of something it published, can be refused as the
  machine's own while that hook is still running, where waiting would have been
  safe.
- **`OnError` no longer receives the failing hook's `UserData`.** The
  `HookContext` handed to `OnError` is a copy of the failing hook's, and it
  carried along whatever that hook had cached in `UserData` — built before the
  error existed. A handler that reused the cache, as vinculum's does, never saw
  the `Error` and `Hook` it was called for.

## [0.7.0] - 2026-09-10

### Added

- **`Instance.QueueDepth()` reports the work a machine has taken on and not
  finished**: events waiting on the mailbox, producers blocked offering one,
  and the event whose hooks are running. `Start`'s init event counts until
  `on_init` returns; the shutdown event `Stop` injects never counts. Unlike
  `Length`, which is unchanged, it includes the event in flight, so zero means
  idle — which is what a host waiting for its pipeline to empty needs to know.

### Fixed

- **An event named exactly `"\x00__init__"` or `"\x00__restore__"` crashed the
  process.** The event loop recognised its own init and restore events by
  name, and an unmatched topic becomes the event name verbatim, so a message
  whose topic was one of those strings — each begins with a NUL byte — closed
  the already-closed `on_init` handshake channel or dereferenced a restore that
  was not there. Internal events are now recognised by a field nothing outside
  the package can set, and those names are delivered like any other.

## [0.6.0] - 2026-09-01

### Changed

- **Delivering an event to an instance no longer counts as handling it.**
  `Instance` reports `bus.Deferred`, so a receiver that acknowledges its broker
  deliveries automatically no longer does so the moment the event is queued. The
  event loop settles instead, once every hook for that event has run.

  It settles as handled, which is honest rather than optimistic: a hook that
  fails is routed to the machine's own `on_error` handler and does not
  propagate, so "the hooks ran" is the outcome the FSM has to report. A
  configuration that wants a hook failure to reach the broker settles from the
  hook itself.

  A panic in a hook nacks before it unwinds. The panic still brings the process
  down; the difference is that the broker hears why now instead of waiting out
  a lease.

### Fixed

- **`OnEvent` no longer reports a dropped event as accepted.** An event handed
  to a stopped instance was silently discarded and `OnEvent` returned `nil`, so
  nothing upstream could tell the difference between an event that was queued
  and one that was thrown away. It now returns `ErrInstanceStopped`, which is a
  refusal rather than a failure: nothing ran, and nothing will.

## [0.5.1] - 2026-06-12

### Fixed

- **`Instance.Stop()` is now safe to call on an instance that was never
  `Start()`ed.** Previously it panicked with `close of nil channel` (the event
  channel is nil until `Start`), and with a `shutdown_event` configured it would
  block forever sending on the nil shutdown channel. This is exactly what config
  validation (`vinculum check`) does — build the config, then tear it down
  without starting — so checking any configuration containing an FSM crashed.
  `Stop()` now returns a no-op when the instance was never started.

## [0.5.0] - 2026-05-29

- **Breaking:** bump `rich-cty-types` to v0.2.0. `Watcher.OnChange` now takes
  a `source Watchable` parameter identifying which Watchable fired the
  notification. Any code that registers a Watcher on an FSM `Instance` must
  update its `OnChange` signature.

## [0.4.0] - 2026-05-27

### Changed

- Changed license to Apache-2.0

## [0.3.1] - 2026-04-23

### Changed

- **Topic matching routes through `vinculum-bus/topicmatch`** — FSM event topic dispatch now honors MQTT 5.0 §4.7.2: filters starting with `+` or `#` no longer match reserved `$`-prefixed topics. Exact and `$`-prefixed patterns are unaffected. Requires vinculum-bus v0.12.0.

## [0.3.0] - 2026-04-22

### Added

- **`Event.Ctx` field**: Event now carries an optional `context.Context` that propagates from the originating caller (e.g. a bus-delivery goroutine or a reactive-expression callback) across the event-queue boundary into hook evaluation. Values (trace spans, auth, etc.) are preserved; cancellation is NOT — the event loop applies `context.WithoutCancel` before invoking hooks, so an upstream cancellation cannot interrupt FSM state transitions mid-flight. Events with a nil `Ctx` fall back to the event loop's own context (the one passed to `Start`). `Instance.OnEvent` (bus subscriber) now sets `Event.Ctx` automatically from the inbound ctx.

### Changed

- **FSM transition span is now a linked root, not a child of the caller's span**. Event loop processing is async relative to whatever enqueued an event; by the time an event is dequeued the enqueuing caller's span has typically ended, so a child relationship would violate OTel's parent-before-child discipline. Transitions now open a new root span with a Link back to the caller's span for causal correlation, matching the pattern used by vinculum-bus's `deliverAsync`. This is a behavior change visible in trace backends: transitions will appear in their own traces, linked to (not nested within) the publishing/triggering trace.

## [0.2.0] - 2026-04-19

### Added

- **Snapshot/restore**: `Get()` with no args returns a consistent snapshot of
  instance state (current state, storage, transition count) as a cty object.
  `Set()` with a single object arg validates and restores a snapshot, replacing
  state and storage atomically. Supports both same-goroutine calls (on_init,
  hooks) and concurrent calls from other goroutines via a priority channel.
  Watchers are notified; no hooks fire during restore.

## [0.1.0] - 2026-04-19

### Added

- Core state machine types: Definition, StateDef, EventDef, TransitionDef
- Instance with key-value storage (Get/Set/Increment)
- Event dispatch with guarded transitions and wildcard (`*`) support
- Hook callbacks: on_init, on_entry, on_exit, on_event, on_change, on_error
- Full hook execution order: on_exit, action, state update, on_entry, on_change, NotifyAll
- Self-transitions with full hook sequence
- Event queue with single-goroutine processing
- bus.Subscriber implementation with MQTT topic pattern matching
- Start/Stop lifecycle with priority shutdown event
- OpenTelemetry tracing with per-transition spans
- cty capsule type for HCL integration
- richcty interfaces: Gettable, Settable, Incrementable, Stateful, Countable, Lengthable, Watchable
