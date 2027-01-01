# Changelog

All notable changes to this project are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/). The project is
`v0.x` until its API has been used by at least two real consumers; minor
versions may break compatibility.

## [Unreleased]

### Changed
- `declare.Config.Validate` rejects a `spread.received_kind` that is ranked strictly above every other kind in `knowledge.source_ranks`, because a relayed copy would then overwrite first-hand facts.
- `declare` no longer keeps package-level tables: the reserved combinator names and the fixed argument names of `knows` and `add_fact` are returned by functions.
- `knowledge.MergePolicy` doc: a policy must treat both facts as read-only. A law pins that `OnAdd` and `OnAddError` receive copies.
- `knowledge.Store.Add`: an existing fact that is already expired at the incoming fact's `Observed` tick is replaced by the incoming copy without consulting the `MergePolicy`. A derived fact with a `TTL` is now found again after it lapses while its premises still hold, and a re-told fact refreshes a lapsed copy.
- `infer`: a rule `TTL` large enough to overflow `now + TTL` now saturates the derived fact's `Expiry` at the largest tick instead of wrapping to a past tick and expiring it at once.
- `knowledge.Store.Find`: a `Query.MinConfidence` of NaN now matches no fact (it used to match every fact, because the floor was tested with `<`). Other out-of-range floors are not clamped: above 1 matches nothing, below 0 matches everything. The spec states the comparison as `confidence >= floor`.
- `spread`: documented, without changing behaviour, when gossip settles (`ReceivedKind` ranks at or below the listeners' first-hand kinds, no confidence-raising `Transform`, unbounded stores; `Spread` does not check ranks) and that delivered copies carry no `Premises`, so the shared slice in the `Transform` doc is the teller's `Encounter.Fact.Prov.Premises`. Behavioural laws for the package are in `spread/laws_test.go`.
- `spread` now resets `FadedAt` to 0 on the listener's copy of a delivered fact; the teller's fact keeps its own.
- Breaking: `spread.Spreader.Transform` now has the named type
  `spread.Transform`, `func(e Encounter, delivered knowledge.Fact) knowledge.Fact`.
  Migrate with a one-line wrapper: `func(_ spread.Encounter, f knowledge.Fact) knowledge.Fact { return old(f) }`.
- Unreleased-API change: `Bindings.OnAdd`, `Bindings.Logger` and `declare.ChainOnAdd` (and the adapters' `Mismatch()` and `OnAdd`) were removed before any release. Observe adds at the store with `knowledge.WithHooks` / `knowledge.WithLogger`, which also sees spread deliveries and inference; mismatches come from `spread.Result.HolderMismatches`.

### Fixed
- `contrib/prometheus` and `contrib/otel`: `WithSourceKinds`, `WithDurationBuckets`, `WithHopBuckets` and `WithConfidenceBuckets` now copy their slice argument when the option is built, as documented. They used to copy it inside `New`, so a caller who reused or changed the slice in between changed the metrics, or made `New` fail. `rumourprom` no longer keeps the duration label list in a package-level variable.
- `declare.Args.Float` now accepts a `uint` or `uint64` above `math.MaxInt64`, and the attribute conditions treat such a value as the number it is (it equalled nothing before).
- `declare.Args.Int` rejects a `json.Number` plain integer outside the `int64` range instead of clamping it to the nearest bound.
- Attribute equality: infinities are equal across float widths and `json.Number`, and a `json.Number` that is not a number (`NaN`, `abc`) equals nothing, itself included.
- `Catalog.RegisterKnowledgeOps` is all-or-nothing: if `add_fact` was already taken, `knows` is no longer left registered.
- `contrib/otel`: an `Unregister` that found nothing in a layer that still has rules now sets `rumour.rules.registered` for that layer, as the Prometheus adapter already did (it used to set the gauge only when a rule was removed).

### Added
- Adapter laws (`contrib/prometheus/laws_test.go`, `contrib/otel/laws_test.go`, shared scenario in `scenario_test.go`): L53-L58 and H36, including a tally of every series against the core's own results and a check of the exposed metrics against the spec table. Repo-wide laws L60 (no `init`, no mutable package state) and L61 (concurrency stated on exported types; `Default...` constructors return fresh values) in `laws_test.go`.
- Law tests for `knowledge`, `spread` and `infer` (`knowledge/laws_test.go`, `spread/laws_test.go`, `infer/laws_test.go`): merge, eviction, expiry, fade, settling, filtering, transforms, inference soundness, monotonicity and accounting.
- `declare/laws_test.go`: behavioural laws H31-H34, H37, H38, L43-L52 and L59 for the declarative loader.
- `internal/lawtest`: tests-only stateful property-test runner (seeded sequences, shrinking, replay by `LAW_SEED`, `WithMinSteps` vacuity guard that draws more sequences until the minimum is met).
- Law tests (`rules/laws_test.go`, `logic/laws_test.go`) protect the documented behaviour of `rules` and `logic`: model-based registry, ordering, stop and error policies, `Unmatched`, layer accounting, scope keys, observers, concurrency, and the combinators. The `rules` spec now states the error-stop `Result.Stopped` value and when a re-entrant `Register` or `Unregister` takes effect more exactly; no behaviour changed.
- Observability, all optional and no-op by default; core stays standard-library only (`log/slog` for logging). Every hook is synchronous and read-only, and repeatable options chain (run in the order given, nil ignored):
  - `knowledge.Hooks` (`OnAdd(f, r)` after every successful `Store.Add` from any caller: `add_fact`, spread delivery, inference; `OnFade(r)` after every `Fade`; see the gap closure below for later changes), `knowledge.WithHooks`, `knowledge.WithLogger` (Warn when an Add evicts facts, Debug summary per Fade).
  - `spread.Hooks.OnSpread(Result, error)` with the joined store errors, `spread.WithHooks`, `spread.WithLogger` (Debug summary per call, one Warn per call when holders mismatched), `spread.Result.HolderMismatches`, and `spread.OnMismatch` (a `TypedOption` for `Typed` and `TypedTransform`).
  - `infer.New(cfg, rules, opts...)` now takes options: `infer.Option`, `infer.Hooks.OnRun(Result, error)`, `infer.WithHooks`, `infer.WithLogger`.
  - `rules.Hooks.OnProcess(Result, error)`, `(*Registry).Observe(Hooks)` (safe at any time, applies from the next `Process`) and `(*Registry).SetLogger`.
  - `spread.Dropped.Each` visits every drop reason, for adapters.
  - `knowledge.Hooks.OnPrune` (superseded below by `PruneResult`) runs on every `Store.Prune`, including with 0. `spread.Result.Withheld` (`Private`, `MaxHops`, with `Each`) counts facts the teller held but never offered; it is not part of `Offered` or `Dropped`, so the `Offered` identity is unchanged.
  - More log lines: Prune Debug; Fade Warn (once per call) when the Fader returned NaN; `Store.Add` Warn on `ErrIdentityMismatch`; `Spread` Warn on store errors and on transform drops, and for a nil or store-less teller (which still returns early without calling `OnSpread`, as there is no `Result`; `Hooks.OnSkip` reports it, see below); `Registry.Register` and `Unregister` Debug.
- Observability gap closure (all additive unless noted; zero values mean "not observed"):
  - `knowledge`: `Store.Len()`; `AddResult.Size`; `FadeResult.Wired` and `.Size`; `PruneResult`; `Hooks.OnAddError(f, reason, err)` with `AddErrorInvalid`, `AddErrorIdentityMismatch` and `AddErrorReasons()` (invalid facts are now logged at Warn); `Hooks.OnFade` now also fires for a store with no Fader (`Wired == false`); `WithClock` and `Hooks.OnDuration(op, d)` (`OpFind`, `OpFade`, `OpPrune`). Breaking, unreleased API: `Hooks.OnPrune` now takes a `PruneResult` instead of an `int`.
  - `rules`: `Result.Layers` (`LayerStats`: candidates, skipped, failed per layer), `Result.Unmatched()`, `Fired.Failed`, `Registry.Layers()`, `Registry.RuleCount(layer)`, `Registry.SetClock`, `Hooks.OnProcessDone`, `Hooks.OnRegister` / `OnUnregister` (`RegisterEvent`, `UnregisterEvent`); the Debug line lists the fired rule IDs. Note: positional `Fired{...}` literals need the new field.
  - `spread`: `Result.SkippedListeners` (with `Each`), `Withheld.BelowSourceConfidence` and `Withheld.Expired`, `Transfer.Hops`, `Hooks.OnSkip` with `SkipNilTeller`, `SkipNoStore`, `SkipReasons()`, `Hooks.OnSpreadDone`, `WithClock`; the `Offered` identity is unchanged.
  - `infer`: `Result.Truncated` (plus a Warn), `Hooks.OnRunDone`, `WithClock`, per-rule derived counts in the Debug line.
  - Adapters: `New(..., opts...)` with `WithSourceKinds`, `WithDurationBuckets`, `WithHopBuckets`, `WithConfidenceBuckets`; `m.ObserveRules(registry)` seeds per-layer series; new metrics for store size, add errors, fade/prune/spread call counts, skipped spreads and listeners, truncation, rule considered/skipped/action errors/unmatched/registered/register/unregister, delivered hops and confidence histograms and operation durations; `fact_adds` gains a `source` label. See `doc/specs/observability-adapters.md`.
- Separate adapter modules `contrib/prometheus` (`rumourprom`) and `contrib/otel` (`rumourotel`): `New(registerer | meter)` then `m.Spread()`, `m.Infer()`, `m.Store()` and `registry.Observe(m.Rules())`. Closed-set label values are zero-seeded. New metrics `rumour_fact_pruned_total` (`rumour.fact.pruned`) and `rumour_spread_withheld_total{reason}` (`rumour.spread.withheld`); `infer_derived{outcome}` is seeded with `inserted` and `replaced` only. See `contrib/README.md`. Spec: `doc/specs/observability-adapters.md`.
- `just release-adapters VERSION`: checks, pins the adapters to VERSION and prints (never runs) the tag and push commands.
- `spread.Typed`, `spread.TypedEncounter` and `spread.TypedTransform`: typed spreading filters and transforms, no hand type assertion (a mismatched holder is blocked / passed through).
- `declare.Attributes`, `declare.AttributeNames`, `declare.DefaultAttributeNames` and `(*Catalog).RegisterAttributeOps`: built-in `attr_equals`, `attr_in`, `attr_same` conditions over a caller-supplied lookup.
- `declare.ArgNames`, `declare.DefaultArgNames`, `Bindings.Discriminators` and `Bindings.ArgNames`; `add_fact` args `discriminator` and `discriminator_from`.
- `spread.Result.Offered` and `spread.Result.Dropped` (`Filtered`, `BackToSource`,
  `BelowMinConfidence`, `TransformDropped`) explain offers that did not arrive.
- `knowledge.FadeResult.Examined` and `Invalid` expose a Fade that is not wired
  up or a Fader returning NaN.
- `knowledge.Fact.FadedAt` (settle point of the last fade; hand-written
  serialisers must persist it), `knowledge.Fader`, `knowledge.FadeResult`,
  `knowledge.WithFader`, `(*Store).Fade(now)`, and `knowledge.Config.Fade`
  (`half_lives`, `default_half_life`, `forget_below`) with a built-in exponential
  half-life policy. Off by default; also loadable through `declare`.

## [0.1.0] - unreleased (first tag candidate)

First complete slice of the library. Standard library only, no third-party
dependencies.

### Added
- `knowledge`: per-holder fact store with confidence, ranked source kinds,
  provenance, expiry, a pluggable merge policy, optional size cap with
  weakest-first eviction, and deterministic queries.
- `logic`: `Condition[C]` and `Action[C]` with the combinators `All`, `Any`,
  `Not`, `Sequence` and `If`.
- `rules`: a layered rule registry over a caller-defined context type, with
  caller-defined layers and scopes, priorities, stop modes (`none`, `layer`,
  `all`) and a configurable action-error policy.
- `spread`: gossip spreading with per-hop decay, confidence floors, a hop limit,
  echo suppression, per-instance filters, private facts that never travel, and
  one optional `Transform` hook.
- `infer`: an immutable inference engine with subject binding, derived facts
  that record their premises, TTLs, and bounded multi-pass chaining.
- `declare`: a catalog of named conditions and actions, JSON loading with
  strict unknown-field rejection, YAML through a caller-supplied decoder, rule,
  filter and inference loading with path-bearing errors, and the built-in
  `knows` and `add_fact` operations.
- A leak guard (`TestNoDomainVocabulary`), import-boundary and documentation
  tests, Example tests in four unrelated domains (spaceport, office, noir,
  hospital ward), and two fuzz tests for the declarative parser.

### Notes
- Not safe for concurrent use: `knowledge.Store`, `spread.Spreader` (against
  shared stores) and `infer.Engine.Run`. Safe: `rules.Registry`,
  `declare.Catalog`.
- Out of scope by design: event delivery, audience selection, a world model,
  contradiction handling, negation in inference, persistence backends.
