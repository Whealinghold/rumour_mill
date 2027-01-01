# Testing rules

Settled. Follow them; mirror the nearest existing `_test.go` for style.

1. Standard library `testing` only, unless the user approves a dependency.
2. Table-driven tests for pure logic. Hermetic: no network, no files outside `t.TempDir()`, no reliance on prior state.
3. Examples in tests and README use an invented neutral domain (e.g. a village notice-board or office gossip), never the originating game.
4. Every config default has a test asserting its value and that overriding it changes behaviour.
5. Concurrency-safe types are tested with `go test -race`.
6. Determinism: tests inject a seeded RNG and a fake clock/tick source.
7. The leak guard test (see `architecture.md`) must pass.
8. Entry points: `go test ./...`, `go test -race ./...`, `go vet ./...`. Add a `justfile` or Makefile with `test`, `test-race`, `lint` and use those names.
9. A phase is not done until tests pass with `-race` and `go vet` is clean.

## Law tests

Behavioural laws (invariants that must hold over random action sequences) use the stateful-property runner `internal/lawtest`. It is tests-only: non-test code must not import it.

- File name: `laws_test.go` in the package under test.
- A `Law[S]` has a `Setup`, weighted `Actions` and `Invariants` checked after every step; an action returns `lawtest.ErrSkip` when it does not apply. Use `WithMinSteps` so a law whose actions all skip fails instead of passing vacuously. When the runs fall short of `WithMinSteps`, the runner draws more sequences (up to ten times as many) before it fails the law.
- Defaults are deterministic (fixed base seed, 200 sequences of at most 40 steps). A failure is shrunk to a minimal sequence and printed with its seed.
- `LAW_SEED=<n>` replays the one sequence with that seed; `LAW_RUNS=<n>` sets the number of sequences; `LAW_RANDOM=1` picks a fresh base seed and logs it.
