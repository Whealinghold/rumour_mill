package rules_test

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"os"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Whealinghold/rumour_mill/internal/lawtest"
	"github.com/Whealinghold/rumour_mill/logic"
	"github.com/Whealinghold/rumour_mill/rules"
)

// ---------------------------------------------------------------------------
// Shared model. A plain Go model of the registry (a slice of rules in
// registration order) plus a reference implementation of the documented
// Process algorithm. It is deliberately written without looking at how the
// library sorts or snapshots, so the laws compare two independent readings of
// the spec.
// ---------------------------------------------------------------------------

var (
	lawScopePool = []string{"a", "b", "c", ""}
	lawIDPool    = []string{"r0", "r1", "r2", "r3", "r4"}
	lawEventPool = []string{"e0", "e1"}
)

// lctx is the caller context used by the laws.
type lctx struct {
	scopes     map[string][]string
	log        []string
	whenCalls  int
	scopeCalls map[string]int
}

func newLctx(scopes map[string][]string) *lctx {
	return &lctx{scopes: scopes, scopeCalls: map[string]int{}}
}

// lrule is the model's description of one rule.
type lrule struct {
	layer, scope, id, event string
	prio                    int
	stop                    rules.StopMode
	hasWhen, when, hasDo    bool
	fail                    error
}

func (lr *lrule) key() string { return lr.layer + "/" + lr.scope + "/" + lr.id }

func (lr *lrule) rule() rules.Rule[*lctx] {
	r := rules.Rule[*lctx]{ID: lr.id, Event: lr.event, Priority: lr.prio, Stop: lr.stop}
	if lr.hasWhen {
		want := lr.when
		r.When = func(c *lctx) bool { c.whenCalls++; return want }
	}
	if lr.hasDo {
		k, fail := lr.key(), lr.fail
		r.Do = func(c *lctx) error { c.log = append(c.log, k); return fail }
	}
	return r
}

type lspec struct {
	name      string
	universal bool
}

type lmodel struct {
	layers []lspec
	rules  []*lrule // registration order
}

func (m *lmodel) spec(name string) (lspec, bool) {
	for _, l := range m.layers {
		if l.name == name {
			return l, true
		}
	}
	return lspec{}, false
}

func (m *lmodel) idx(layer, scope, id string) int {
	return slices.IndexFunc(m.rules, func(r *lrule) bool { return r.layer == layer && r.scope == scope && r.id == id })
}

func (m *lmodel) count(layer string) int {
	n := 0
	for _, r := range m.rules {
		if r.layer == layer {
			n++
		}
	}
	return n
}

func (m *lmodel) layerNames() []string {
	out := make([]string, len(m.layers))
	for i, l := range m.layers {
		out[i] = l.name
	}
	return out
}

func (m *lmodel) registry(cfg rules.Config) *rules.Registry[*lctx] {
	layers := make([]rules.Layer[*lctx], len(m.layers))
	for i, ls := range m.layers {
		layers[i] = rules.Layer[*lctx]{Name: ls.name}
		if !ls.universal {
			name := ls.name
			layers[i].Scopes = func(c *lctx) []string { c.scopeCalls[name]++; return c.scopes[name] }
		}
	}
	r, err := rules.NewRegistry(cfg, layers...)
	if err != nil {
		panic(err)
	}
	return r
}

// wantRegister is the sentinel Register must return for lr (nil: success). The
// generators produce at most one defect per rule, so precedence between
// defects is never needed.
func (m *lmodel) wantRegister(lr *lrule) error {
	ls, ok := m.spec(lr.layer)
	switch {
	case !ok:
		return rules.ErrUnknownLayer
	case lr.id == "" || lr.event == "":
		return rules.ErrInvalidRule
	case lr.stop != rules.StopNone && lr.stop != rules.StopLayer && lr.stop != rules.StopAll:
		return rules.ErrInvalidRule
	case ls.universal && lr.scope != "":
		return rules.ErrInvalidRule
	case m.idx(lr.layer, lr.scope, lr.id) >= 0:
		return rules.ErrDuplicateRule
	}
	return nil
}

// lexp is the reference outcome of one Process call.
type lexp struct {
	fired      []rules.Fired
	log        []string
	stopped    rules.StopMode
	layers     []rules.LayerStats
	errs       []error
	errKeys    []string
	whenCalls  int
	scopeCalls map[string]int
}

// ref runs the documented algorithm over the model.
func (m *lmodel) ref(scopes map[string][]string, event string, stopOnErr bool) lexp {
	e := lexp{scopeCalls: map[string]int{}}
walk:
	for _, ls := range m.layers {
		var keys []string
		if ls.universal {
			keys = []string{""}
		} else {
			e.scopeCalls[ls.name]++
			for _, k := range scopes[ls.name] {
				if !slices.Contains(keys, k) {
					keys = append(keys, k)
				}
			}
		}
		type cand struct {
			r   *lrule
			pos int
		}
		var cands []cand
		for pos, k := range keys {
			for _, r := range m.rules {
				if r.layer == ls.name && r.scope == k && r.event == event {
					cands = append(cands, cand{r, pos})
				}
			}
		}
		sort.SliceStable(cands, func(i, j int) bool {
			if cands[i].r.prio != cands[j].r.prio {
				return cands[i].r.prio < cands[j].r.prio
			}
			return cands[i].pos < cands[j].pos
		})
		e.layers = append(e.layers, rules.LayerStats{Layer: ls.name, Candidates: len(cands)})
		li := len(e.layers) - 1
	layer:
		for _, c := range cands {
			if c.r.hasWhen {
				e.whenCalls++
				if !c.r.when {
					e.layers[li].Skipped++
					continue
				}
			}
			f := rules.Fired{Layer: ls.name, Scope: c.r.scope, RuleID: c.r.id}
			if c.r.hasDo {
				e.log = append(e.log, c.r.key())
				if c.r.fail != nil {
					f.Failed = true
					e.layers[li].Failed++
					e.errs = append(e.errs, c.r.fail)
					e.errKeys = append(e.errKeys, c.r.key())
				}
			}
			e.fired = append(e.fired, f)
			if f.Failed && stopOnErr {
				break walk
			}
			switch c.r.stop {
			case rules.StopAll:
				e.stopped = rules.StopAll
				break walk
			case rules.StopLayer:
				if e.stopped == rules.StopNone {
					e.stopped = rules.StopLayer
				}
				break layer
			}
		}
	}
	return e
}

// anyCandidate reports, straight from the model, whether any rule matches the
// event under the context's scope keys in any layer.
func (m *lmodel) anyCandidate(scopes map[string][]string, event string) bool {
	for _, r := range m.rules {
		ls, _ := m.spec(r.layer)
		if r.event != event {
			continue
		}
		if ls.universal || slices.Contains(scopes[r.layer], r.scope) {
			return true
		}
	}
	return false
}

// check runs Process on reg with a fresh context and compares everything
// observable against the reference.
func (m *lmodel) check(reg *rules.Registry[*lctx], scopes map[string][]string, event string, stopOnErr bool) (rules.Result, error, error) {
	c := newLctx(scopes)
	res, err := reg.Process(c, event)
	exp := m.ref(scopes, event, stopOnErr)
	switch {
	case !slices.Equal(res.Fired, exp.fired):
		return res, err, fmt.Errorf("Fired = %v, want %v", res.Fired, exp.fired)
	case !slices.Equal(c.log, exp.log):
		return res, err, fmt.Errorf("actions ran %v, want %v", c.log, exp.log)
	case res.Stopped != exp.stopped:
		return res, err, fmt.Errorf("Stopped = %q, want %q", res.Stopped, exp.stopped)
	case !slices.Equal(res.Layers, exp.layers):
		return res, err, fmt.Errorf("Layers = %v, want %v", res.Layers, exp.layers)
	case c.whenCalls != exp.whenCalls:
		return res, err, fmt.Errorf("conditions evaluated %d times, want %d", c.whenCalls, exp.whenCalls)
	case res.Unmatched() != !m.anyCandidate(scopes, event):
		return res, err, fmt.Errorf("Unmatched() = %v but model candidates = %v", res.Unmatched(), m.anyCandidate(scopes, event))
	}
	for _, ls := range m.layers {
		if !ls.universal && c.scopeCalls[ls.name] != exp.scopeCalls[ls.name] {
			return res, err, fmt.Errorf("Scopes of %s called %d times, want %d", ls.name, c.scopeCalls[ls.name], exp.scopeCalls[ls.name])
		}
	}
	if len(exp.errs) == 0 {
		if err != nil {
			return res, err, fmt.Errorf("error %v, want nil", err)
		}
		return res, err, nil
	}
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return res, err, fmt.Errorf("error %T is not a joined error, want %d joined", err, len(exp.errs))
	}
	got := joined.Unwrap()
	if len(got) != len(exp.errs) {
		return res, err, fmt.Errorf("%d joined errors, want %d", len(got), len(exp.errs))
	}
	for i := range got {
		if !errors.Is(got[i], exp.errs[i]) || !strings.Contains(got[i].Error(), exp.errKeys[i]) {
			return res, err, fmt.Errorf("joined error %d = %q, want it to wrap %v and name %s", i, got[i], exp.errs[i], exp.errKeys[i])
		}
	}
	return res, err, nil
}

// ---- generators -----------------------------------------------------------

type genOpts struct {
	pStopLayer, pStopAll float64
	pFail                float64
	pDefect              float64
}

func genLayers(r *rand.Rand, lo, hi int) []lspec {
	n := lo + r.Intn(hi-lo+1)
	out := make([]lspec, n)
	for i := range out {
		out[i] = lspec{name: "L" + strconv.Itoa(i), universal: lawtest.Chance(r, 0.3)}
	}
	return out
}

func genScopes(r *rand.Rand, m *lmodel) map[string][]string {
	out := map[string][]string{}
	for _, ls := range m.layers {
		if ls.universal {
			continue
		}
		n := r.Intn(5)
		if n == 0 {
			continue // nil: no keys at all
		}
		for range n {
			out[ls.name] = append(out[ls.name], lawtest.Pick(r, lawScopePool)) // duplicates welcome
		}
	}
	return out
}

func genRule(r *rand.Rand, m *lmodel, o genOpts) *lrule {
	ls := lawtest.Pick(r, m.layers)
	lr := &lrule{
		layer: ls.name,
		scope: lawtest.Pick(r, lawScopePool),
		id:    lawtest.Pick(r, lawIDPool),
		event: lawtest.Pick(r, lawEventPool),
		prio:  r.Intn(5) - 2, // a small range, so ties are the norm
		hasDo: !lawtest.Chance(r, 0.15),
	}
	if ls.universal {
		lr.scope = ""
	}
	if lawtest.Chance(r, 0.5) {
		lr.hasWhen, lr.when = true, lawtest.Chance(r, 0.7)
	}
	switch p := r.Float64(); {
	case p < o.pStopAll:
		lr.stop = rules.StopAll
	case p < o.pStopAll+o.pStopLayer:
		lr.stop = rules.StopLayer
	}
	if lr.hasDo && lawtest.Chance(r, o.pFail) {
		lr.fail = errors.New("boom " + lr.key())
	}
	if lawtest.Chance(r, o.pDefect) { // exactly one defect
		switch r.Intn(5) {
		case 0:
			lr.layer = "nowhere"
		case 1:
			lr.id = ""
		case 2:
			lr.event = ""
		case 3:
			lr.stop = "bogus"
		case 4:
			if ls.universal {
				lr.scope = "a"
			} else {
				lr.id = ""
			}
		}
	}
	return lr
}

// addIfNew registers lr with reg and the model, comparing the sentinel.
func (m *lmodel) register(reg *rules.Registry[*lctx], lr *lrule) error {
	want := m.wantRegister(lr)
	err := reg.Register(lr.layer, lr.scope, lr.rule())
	if want == nil {
		if err != nil {
			return fmt.Errorf("Register %s: %v, want success", lr.key(), err)
		}
		m.rules = append(m.rules, lr)
		return nil
	}
	if !errors.Is(err, want) {
		return fmt.Errorf("Register %s: %v, want %v", lr.key(), err, want)
	}
	return nil
}

func (m *lmodel) unregister(reg *rules.Registry[*lctx], layer, scope, id string) error {
	i := m.idx(layer, scope, id)
	got := reg.Unregister(layer, scope, id)
	if got != (i >= 0) {
		return fmt.Errorf("Unregister %s/%s/%s = %v, model says it existed = %v", layer, scope, id, got, i >= 0)
	}
	if i >= 0 {
		m.rules = slices.Delete(m.rules, i, i+1)
	}
	return nil
}

// pickTarget returns an existing rule's coordinates 70% of the time, else a random tuple.
func (m *lmodel) pickTarget(r *rand.Rand) (layer, scope, id string) {
	if len(m.rules) > 0 && lawtest.Chance(r, 0.7) {
		x := lawtest.Pick(r, m.rules)
		return x.layer, x.scope, x.id
	}
	return lawtest.Pick(r, m.layers).name, lawtest.Pick(r, lawScopePool), lawtest.Pick(r, lawIDPool)
}

// coverage counts what the laws actually exercised, so a generator that stops
// reaching an edge case fails loudly instead of passing vacuously.
type coverage struct {
	mu sync.Mutex
	m  map[string]int
}

func (c *coverage) hit(name string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]int{}
	}
	c.m[name]++
}

// require fails t when an edge case was seen fewer than min times. A replay of
// one seed (LAW_SEED) does not have to reach every case.
func (c *coverage) require(t *testing.T, name string, min int) {
	t.Helper()
	if os.Getenv("LAW_SEED") != "" || t.Failed() {
		return
	}
	c.mu.Lock()
	n := c.m[name]
	c.mu.Unlock()
	if n < min {
		t.Errorf("edge case %q reached %d times, want at least %d: the generator no longer covers it", name, n, min)
	}
}

// refState is the system under test of the reference-model laws.
type refState struct {
	m       *lmodel
	reg     *rules.Registry[*lctx]
	stopErr bool
}

// refLaw builds a law of random Register, Unregister and Process calls checked
// against the reference model. extra adds independent properties of each Result.
func refLaw(name string, o genOpts, cfg rules.Config, initial int, cov *coverage, extra func(m *lmodel, res rules.Result, err error, stopOnErr bool) error) lawtest.Law[*refState] {
	events := append(slices.Clone(lawEventPool), "unregistered")
	return lawtest.Law[*refState]{
		Name: name,
		Setup: func(r *rand.Rand) *refState {
			m := &lmodel{layers: genLayers(r, 1, 4)}
			s := &refState{m: m, reg: m.registry(cfg), stopErr: cfg.OnActionError == rules.StopOnError}
			for range initial {
				if err := m.register(s.reg, genRule(r, m, o)); err != nil {
					panic(err)
				}
			}
			return s
		},
		Actions: []lawtest.Action[*refState]{
			{Name: "register", Weight: 6, Run: func(s *refState, r *rand.Rand) (string, error) {
				lr := genRule(r, s.m, o)
				want := s.m.wantRegister(lr)
				if want != nil {
					cov.hit("register error")
				}
				if want == rules.ErrDuplicateRule {
					cov.hit("duplicate")
				}
				return fmt.Sprintf("Register(%s, event %s, prio %d, stop %q, when %v/%v, fail %v)", lr.key(), lr.event, lr.prio, lr.stop, lr.hasWhen, lr.when, lr.fail != nil),
					s.m.register(s.reg, lr)
			}},
			{Name: "unregister", Weight: 3, Run: func(s *refState, r *rand.Rand) (string, error) {
				l, sc, id := s.m.pickTarget(r)
				if s.m.idx(l, sc, id) >= 0 {
					cov.hit("unregister existing")
				} else {
					cov.hit("unregister missing")
				}
				return fmt.Sprintf("Unregister(%s, %q, %s)", l, sc, id), s.m.unregister(s.reg, l, sc, id)
			}},
			{Name: "process", Weight: 6, Run: func(s *refState, r *rand.Rand) (string, error) {
				scopes, ev := genScopes(r, s.m), lawtest.Pick(r, events)
				res, err, cerr := s.m.check(s.reg, scopes, ev, s.stopErr)
				desc := fmt.Sprintf("Process(scopes %v, %s)", scopes, ev)
				if cerr != nil {
					return desc, cerr
				}
				switch {
				case res.Unmatched():
					cov.hit("unmatched")
				case len(res.Fired) >= 3:
					cov.hit("3+ fired")
				}
				if res.Stopped == rules.StopAll {
					cov.hit("stop all")
				}
				if res.Stopped == rules.StopLayer {
					cov.hit("stop layer")
				}
				if err != nil {
					cov.hit("errors")
				}
				for _, l := range res.Layers {
					if l.Skipped > 0 {
						cov.hit("skipped")
					}
				}
				for _, ks := range scopes {
					if len(ks) != len(dedupe(ks)) {
						cov.hit("duplicate scope keys")
					}
				}
				if extra != nil {
					return desc, extra(s.m, res, err, s.stopErr)
				}
				return desc, nil
			}},
		},
		Invariants: []func(s *refState) error{
			func(s *refState) error {
				for _, ls := range s.m.layers {
					if got, want := s.reg.RuleCount(ls.name), s.m.count(ls.name); got != want {
						return fmt.Errorf("RuleCount(%s) = %d, model has %d", ls.name, got, want)
					}
				}
				if got := s.reg.RuleCount("nowhere") + s.reg.RuleCount(""); got != 0 {
					return fmt.Errorf("RuleCount(unknown layer) = %d, want 0", got)
				}
				if got := s.reg.Layers(); !slices.Equal(got, s.m.layerNames()) {
					return fmt.Errorf("Layers() = %v, want %v", got, s.m.layerNames())
				}
				return nil
			},
		},
	}
}

func dedupe(xs []string) []string {
	var out []string
	for _, x := range xs {
		if !slices.Contains(out, x) {
			out = append(out, x)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// H27: model-based registry.
// ---------------------------------------------------------------------------

func TestLaw_H27_RegistryMatchesPlainModel(t *testing.T) {
	var cov coverage
	// Continue-on-error, no stops, no failing actions: pure ordering and bookkeeping.
	law := refLaw("H27 registry vs model", genOpts{pDefect: 0.12}, rules.DefaultConfig(), 3, &cov, nil)
	lawtest.Run(t, law, lawtest.WithMinSteps(4000))
	for _, c := range []struct {
		name string
		min  int
	}{
		{"3+ fired", 80}, {"unmatched", 100}, {"skipped", 100}, {"duplicate scope keys", 100},
		{"register error", 100}, {"duplicate", 30}, {"unregister existing", 100}, {"unregister missing", 50},
	} {
		cov.require(t, c.name, c.min)
	}
}

func TestLaw_H27_OrderIsLayerThenPriorityThenKeyPositionThenRegistration(t *testing.T) {
	// A hand-built case with one rule per rung of the ordering ladder, so the
	// model and the library cannot be wrong in the same way.
	scopes := map[string][]string{"g": {"y", "x"}}
	layers := []rules.Layer[*lctx]{
		{Name: "all"},
		{Name: "g", Scopes: func(c *lctx) []string { return c.scopes["g"] }},
		{Name: "me"},
	}
	reg, err := rules.NewRegistry(rules.DefaultConfig(), layers...)
	if err != nil {
		t.Fatal(err)
	}
	add := func(layer, scope, id string, prio int) {
		t.Helper()
		lr := &lrule{layer: layer, scope: scope, id: id, event: "e", prio: prio, hasDo: true}
		if err := reg.Register(layer, scope, lr.rule()); err != nil {
			t.Fatal(err)
		}
	}
	add("me", "", "m1", -100)   // last layer beats nothing: layer order first
	add("g", "x", "x-late", 0)  // key position 1
	add("g", "y", "y-first", 0) // key position 0
	add("g", "x", "x-urgent", -1)
	add("g", "y", "y-second", 0) // same key, registered after y-first
	add("g", "y", "y-slow", 5)
	add("all", "", "a1", 9)
	c := newLctx(scopes)
	if _, err := reg.Process(c, "e"); err != nil {
		t.Fatal(err)
	}
	want := []string{"all//a1", "g/x/x-urgent", "g/y/y-first", "g/y/y-second", "g/x/x-late", "g/y/y-slow", "me//m1"}
	if !slices.Equal(c.log, want) {
		t.Errorf("order = %v\nwant    %v", c.log, want)
	}
}

// ---------------------------------------------------------------------------
// H28: stop semantics.
// ---------------------------------------------------------------------------

// checkStopProps states the stop semantics directly from a Result and the
// model, without re-running the algorithm.
func checkStopProps(m *lmodel, res rules.Result, _ error, _ bool) error {
	stopOf := func(f rules.Fired) rules.StopMode { return m.rules[m.idx(f.Layer, f.Scope, f.RuleID)].stop }
	var sawAll, sawLayer bool
	for i, f := range res.Fired {
		lr := m.rules[m.idx(f.Layer, f.Scope, f.RuleID)]
		if lr.hasWhen && !lr.when {
			return fmt.Errorf("rule %s fired though its When is false", lr.key())
		}
		switch stopOf(f) {
		case rules.StopAll:
			sawAll = true
			if i != len(res.Fired)-1 {
				return fmt.Errorf("rules fired after StopAll rule %s: %v", lr.key(), res.Fired[i+1:])
			}
		case rules.StopLayer:
			sawLayer = true
			for _, g := range res.Fired[i+1:] {
				if g.Layer == f.Layer {
					return fmt.Errorf("rule %s/%s/%s fired after StopLayer rule %s in the same layer", g.Layer, g.Scope, g.RuleID, lr.key())
				}
			}
		}
	}
	want := rules.StopNone
	switch {
	case sawAll:
		want = rules.StopAll // outranks StopLayer whichever fired first
	case sawLayer:
		want = rules.StopLayer
	}
	if res.Stopped != want {
		return fmt.Errorf("Stopped = %q, want %q from the fired stop modes", res.Stopped, want)
	}
	if sawAll {
		last := res.Fired[len(res.Fired)-1]
		if got := res.Layers[len(res.Layers)-1].Layer; got != last.Layer {
			return fmt.Errorf("StopAll in layer %s but Layers ends at %s", last.Layer, got)
		}
	}
	return nil
}

func TestLaw_H28_StopSemantics(t *testing.T) {
	var cov coverage
	o := genOpts{pStopLayer: 0.25, pStopAll: 0.12, pDefect: 0.05}
	law := refLaw("H28 stop semantics", o, rules.DefaultConfig(), 10, &cov, checkStopProps)
	lawtest.Run(t, law, lawtest.WithMinSteps(4000))
	cov.require(t, "stop all", 100)
	cov.require(t, "stop layer", 100)
	cov.require(t, "skipped", 100)
}

func TestLaw_H28_StopAllOutranksStopLayer(t *testing.T) {
	// StopLayer in an early layer, StopAll in a later one, and the reverse
	// reading of the same rules: Stopped is StopAll either way.
	reg, err := rules.NewRegistry(rules.DefaultConfig(), rules.Layer[*lctx]{Name: "one"}, rules.Layer[*lctx]{Name: "two"}, rules.Layer[*lctx]{Name: "three"})
	if err != nil {
		t.Fatal(err)
	}
	add := func(layer, id string, stop rules.StopMode, when bool) {
		lr := &lrule{layer: layer, id: id, event: "e", stop: stop, hasWhen: true, when: when, hasDo: true}
		if err := reg.Register(layer, "", lr.rule()); err != nil {
			t.Fatal(err)
		}
	}
	add("one", "layer-stop", rules.StopLayer, true)
	add("one", "never-runs", rules.StopNone, true)
	add("two", "all-stop-but-false", rules.StopAll, false) // a false When never stops
	add("two", "all-stop", rules.StopAll, true)
	add("three", "unreached", rules.StopNone, true)
	c := newLctx(nil)
	res, err := reg.Process(c, "e")
	if err != nil {
		t.Fatal(err)
	}
	if res.Stopped != rules.StopAll {
		t.Errorf("Stopped = %q, want all", res.Stopped)
	}
	if want := []string{"one//layer-stop", "two//all-stop"}; !slices.Equal(c.log, want) {
		t.Errorf("ran %v, want %v", c.log, want)
	}
	if len(res.Layers) != 2 {
		t.Errorf("Layers = %v, want the two reached layers", res.Layers)
	}
}

func TestLaw_H28_FalseConditionNeverStopsAndStopNeedsNoAction(t *testing.T) {
	for _, stop := range []rules.StopMode{rules.StopLayer, rules.StopAll} {
		t.Run(string(stop), func(t *testing.T) {
			reg, _ := rules.NewRegistry(rules.DefaultConfig(), rules.Layer[*lctx]{Name: "one"}, rules.Layer[*lctx]{Name: "two"})
			// A false-When stopper first, a no-action stopper that is true after it.
			_ = reg.Register("one", "", (&lrule{layer: "one", id: "off", event: "e", prio: 0, stop: stop, hasWhen: true, hasDo: true}).rule())
			_ = reg.Register("one", "", (&lrule{layer: "one", id: "after", event: "e", prio: 1, hasDo: true}).rule())
			_ = reg.Register("two", "", (&lrule{layer: "two", id: "next", event: "e", hasDo: true}).rule())
			c := newLctx(nil)
			res, _ := reg.Process(c, "e")
			if want := []string{"one//after", "two//next"}; !slices.Equal(c.log, want) || res.Stopped != rules.StopNone {
				t.Fatalf("ran %v stopped %q: a false When must not stop", c.log, res.Stopped)
			}
			// A stopper with no Do at all still stops.
			_ = reg.Register("one", "", rules.Rule[*lctx]{ID: "silent", Event: "e", Priority: -1, Stop: stop})
			c = newLctx(nil)
			res, _ = reg.Process(c, "e")
			wantLog := []string{"two//next"}
			if stop == rules.StopAll {
				wantLog = nil
			}
			if !slices.Equal(c.log, wantLog) || res.Stopped != stop {
				t.Fatalf("after silent stopper: ran %v stopped %q, want %v and %q", c.log, res.Stopped, wantLog, stop)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// H29: error policy.
// ---------------------------------------------------------------------------

type policyState struct {
	m          *lmodel
	cont, stop *rules.Registry[*lctx]
	hookRes    []rules.Result
	hookErr    []error
}

func TestLaw_H29_ErrorPolicy(t *testing.T) {
	var cov coverage
	o := genOpts{pStopLayer: 0.15, pStopAll: 0.08, pFail: 0.3, pDefect: 0.05}
	events := append(slices.Clone(lawEventPool), "unregistered")
	law := lawtest.Law[*policyState]{
		Name: "H29 error policy",
		Setup: func(r *rand.Rand) *policyState {
			m := &lmodel{layers: genLayers(r, 1, 4)}
			cfg := rules.DefaultConfig()
			if lawtest.Chance(r, 0.5) {
				cfg = rules.Config{} // the zero Config means continue
			}
			s := &policyState{m: m, cont: m.registry(cfg), stop: m.registry(rules.Config{OnActionError: rules.StopOnError})}
			s.stop.Observe(rules.Hooks{OnProcess: func(res rules.Result, err error) {
				s.hookRes, s.hookErr = append(s.hookRes, res), append(s.hookErr, err)
			}})
			for range 10 {
				lr := genRule(r, m, o)
				if m.wantRegister(lr) != nil {
					continue
				}
				_ = s.stop.Register(lr.layer, lr.scope, lr.rule())
				if err := m.register(s.cont, lr); err != nil {
					panic(err)
				}
			}
			return s
		},
		Actions: []lawtest.Action[*policyState]{
			{Name: "register", Weight: 2, Run: func(s *policyState, r *rand.Rand) (string, error) {
				lr := genRule(r, s.m, o)
				if s.m.wantRegister(lr) != nil {
					return "", lawtest.ErrSkip
				}
				_ = s.stop.Register(lr.layer, lr.scope, lr.rule())
				return "Register " + lr.key(), s.m.register(s.cont, lr)
			}},
			{Name: "process", Weight: 8, Run: func(s *policyState, r *rand.Rand) (string, error) {
				scopes, ev := genScopes(r, s.m), lawtest.Pick(r, events)
				desc := fmt.Sprintf("Process(scopes %v, %s)", scopes, ev)
				resC, errC, cerr := s.m.check(s.cont, scopes, ev, false)
				if cerr != nil {
					return desc, fmt.Errorf("continue mode: %w", cerr)
				}
				hooksBefore := len(s.hookRes)
				resS, errS, cerr := s.m.check(s.stop, scopes, ev, true)
				if cerr != nil {
					return desc, fmt.Errorf("stop mode: %w", cerr)
				}
				// The hook saw the early return too, exactly once, with what was returned.
				if len(s.hookRes) != hooksBefore+1 || !slices.Equal(s.hookRes[hooksBefore].Fired, resS.Fired) || s.hookErr[hooksBefore] != errS {
					return desc, errors.New("OnProcess did not run exactly once with the returned Result and error")
				}

				// Continue: every candidate that passes its When runs; all failures are joined.
				failed := 0
				for _, f := range resC.Fired {
					if f.Failed {
						failed++
					}
				}
				sumFailed := 0
				for _, l := range resC.Layers {
					sumFailed += l.Failed
				}
				if failed != sumFailed {
					return desc, fmt.Errorf("Fired.Failed count %d != LayerStats.Failed sum %d", failed, sumFailed)
				}
				if (failed == 0) != (errC == nil) {
					return desc, fmt.Errorf("%d failures but error %v", failed, errC)
				}
				if failed > 0 {
					cov.hit("continue with errors")
					if n := len(errC.(interface{ Unwrap() []error }).Unwrap()); n != failed {
						return desc, fmt.Errorf("%d joined errors for %d failures", n, failed)
					}
				}

				// Stop: the walk is the continue walk cut right after its first failure.
				first := slices.IndexFunc(resC.Fired, func(f rules.Fired) bool { return f.Failed })
				if first < 0 {
					cov.hit("no failure")
					if !slices.Equal(resS.Fired, resC.Fired) || errS != nil || resS.Stopped != resC.Stopped || !slices.Equal(resS.Layers, resC.Layers) {
						return desc, errors.New("without a failing rule both policies must produce the same Result")
					}
					return desc, nil
				}
				cov.hit("stop cut short")
				if want := resC.Fired[:first+1]; !slices.Equal(resS.Fired, want) {
					return desc, fmt.Errorf("stop mode fired %v, want the prefix %v", resS.Fired, want)
				}
				if errS == nil || len(errS.(interface{ Unwrap() []error }).Unwrap()) != 1 {
					return desc, fmt.Errorf("stop mode error = %v, want exactly the first failure", errS)
				}
				if resS.Stopped == rules.StopAll {
					return desc, errors.New("an action-error stop is not a StopAll")
				}
				if last := resS.Layers[len(resS.Layers)-1].Layer; last != resS.Fired[first].Layer {
					return desc, fmt.Errorf("Layers ends at %s, want the failing rule's layer %s", last, resS.Fired[first].Layer)
				}
				return desc, nil
			}},
		},
	}
	lawtest.Run(t, law, lawtest.WithMinSteps(3000))
	cov.require(t, "continue with errors", 200)
	cov.require(t, "stop cut short", 200)
	cov.require(t, "no failure", 100)
}

func TestLaw_H29_FailedRuleStillAppliesItsStopInContinueMode(t *testing.T) {
	for _, tc := range []struct {
		stop     rules.StopMode
		wantLog  []string
		wantStop rules.StopMode
	}{
		{rules.StopNone, []string{"L0//bad", "L0//next", "L1//other"}, rules.StopNone},
		{rules.StopLayer, []string{"L0//bad", "L1//other"}, rules.StopLayer},
		{rules.StopAll, []string{"L0//bad"}, rules.StopAll},
	} {
		t.Run(string(tc.stop), func(t *testing.T) {
			m := &lmodel{layers: []lspec{{"L0", true}, {"L1", true}}}
			reg := m.registry(rules.DefaultConfig())
			boom := errors.New("boom")
			_ = reg.Register("L0", "", (&lrule{layer: "L0", id: "bad", event: "e", prio: 0, stop: tc.stop, hasDo: true, fail: boom}).rule())
			_ = reg.Register("L0", "", (&lrule{layer: "L0", id: "next", event: "e", prio: 1, hasDo: true}).rule())
			_ = reg.Register("L1", "", (&lrule{layer: "L1", id: "other", event: "e", hasDo: true}).rule())
			c := newLctx(nil)
			res, err := reg.Process(c, "e")
			if !errors.Is(err, boom) || !slices.Equal(c.log, tc.wantLog) || res.Stopped != tc.wantStop {
				t.Errorf("ran %v stopped %q err %v, want %v and %q", c.log, res.Stopped, err, tc.wantLog, tc.wantStop)
			}
			// With stop-on-error the failing rule ends Process before its own Stop applies.
			regS, _ := rules.NewRegistry(rules.Config{OnActionError: rules.StopOnError}, rules.Layer[*lctx]{Name: "L0"}, rules.Layer[*lctx]{Name: "L1"})
			_ = regS.Register("L0", "", (&lrule{layer: "L0", id: "bad", event: "e", prio: 0, stop: tc.stop, hasDo: true, fail: boom}).rule())
			_ = regS.Register("L0", "", (&lrule{layer: "L0", id: "next", event: "e", prio: 1, hasDo: true}).rule())
			c = newLctx(nil)
			res, err = regS.Process(c, "e")
			if !errors.Is(err, boom) || !slices.Equal(c.log, []string{"L0//bad"}) || res.Stopped != rules.StopNone || len(res.Layers) != 1 {
				t.Errorf("stop policy: ran %v stopped %q layers %v err %v", c.log, res.Stopped, res.Layers, err)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// H30: Unmatched.
// ---------------------------------------------------------------------------

func TestLaw_H30_UnmatchedExactlyWhenNoLayerHadACandidate(t *testing.T) {
	var cov coverage
	// Sparse registries and mostly unknown events keep Unmatched in play;
	// m.check compares Unmatched with the model on every Process call.
	o := genOpts{pStopLayer: 0.2, pStopAll: 0.1, pFail: 0.2, pDefect: 0.05}
	law := refLaw("H30 unmatched", o, rules.DefaultConfig(), 2, &cov, func(m *lmodel, res rules.Result, err error, _ bool) error {
		sum := 0
		for _, l := range res.Layers {
			sum += l.Candidates
		}
		if res.Unmatched() != (sum == 0) {
			return fmt.Errorf("Unmatched() = %v with %d total candidates", res.Unmatched(), sum)
		}
		if res.Unmatched() && (len(res.Fired) != 0 || err != nil || res.Stopped != rules.StopNone) {
			return fmt.Errorf("an unmatched event did something: fired %v stopped %q err %v", res.Fired, res.Stopped, err)
		}
		return nil
	})
	lawtest.Run(t, law, lawtest.WithMinSteps(4000))
	cov.require(t, "unmatched", 300)
	cov.require(t, "3+ fired", 50)
}

func TestLaw_H30_UnmatchedOnResultValues(t *testing.T) {
	for _, tc := range []struct {
		name string
		res  rules.Result
		want bool
	}{
		{"zero Result", rules.Result{}, true},
		{"layers with zero candidates", rules.Result{Layers: []rules.LayerStats{{Layer: "a"}, {Layer: "b", Skipped: 0}}}, true},
		{"one layer has a candidate", rules.Result{Layers: []rules.LayerStats{{Layer: "a"}, {Layer: "b", Candidates: 1, Skipped: 1}}}, false},
		{"candidates all skipped are still candidates", rules.Result{Layers: []rules.LayerStats{{Layer: "a", Candidates: 3, Skipped: 3}}}, false},
	} {
		if got := tc.res.Unmatched(); got != tc.want {
			t.Errorf("%s: Unmatched() = %v, want %v", tc.name, got, tc.want)
		}
	}
	t.Run("registry without layers", func(t *testing.T) {
		reg, err := rules.NewRegistry[*lctx](rules.Config{})
		if err != nil {
			t.Fatal(err)
		}
		res, err := reg.Process(newLctx(nil), "e")
		if err != nil || !res.Unmatched() || len(res.Layers) != 0 {
			t.Errorf("res %+v err %v", res, err)
		}
	})
	t.Run("a typo and the real event on the same context", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"all", true}, {"grp", false}}}
		reg := m.registry(rules.DefaultConfig())
		_ = reg.Register("grp", "x", (&lrule{layer: "grp", scope: "x", id: "r", event: "real", hasDo: true}).rule())
		for _, tc := range []struct {
			scopes map[string][]string
			event  string
			want   bool
		}{
			{map[string][]string{"grp": {"x"}}, "real", false},
			{map[string][]string{"grp": {"x"}}, "rael", true},
			{map[string][]string{"grp": {"y"}}, "real", true}, // the rule exists but not under this context's keys
			{nil, "real", true},
		} {
			if res, _ := reg.Process(newLctx(tc.scopes), tc.event); res.Unmatched() != tc.want {
				t.Errorf("scopes %v event %q: Unmatched() = %v, want %v", tc.scopes, tc.event, res.Unmatched(), tc.want)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L39: LayerStats accounting.
// ---------------------------------------------------------------------------

func checkAccounting(m *lmodel, res rules.Result, _ error, stopOnErr bool) error {
	if len(res.Layers) > len(m.layers) {
		return fmt.Errorf("%d Layers entries for %d layers", len(res.Layers), len(m.layers))
	}
	for i, l := range res.Layers {
		if l.Layer != m.layers[i].name {
			return fmt.Errorf("Layers[%d] = %s, want %s (one entry per layer reached, in order)", i, l.Layer, m.layers[i].name)
		}
	}
	ended := false
	if n := len(res.Fired); n > 0 {
		last := res.Fired[n-1]
		lr := m.rules[m.idx(last.Layer, last.Scope, last.RuleID)]
		ended = lr.stop == rules.StopAll || (stopOnErr && last.Failed)
	}
	if !ended && len(res.Layers) != len(m.layers) {
		return fmt.Errorf("Process was not ended early but reached %d of %d layers", len(res.Layers), len(m.layers))
	}
	if ended && res.Layers[len(res.Layers)-1].Layer != res.Fired[len(res.Fired)-1].Layer {
		return fmt.Errorf("Process ended in %s but Layers ends at %s", res.Fired[len(res.Fired)-1].Layer, res.Layers[len(res.Layers)-1].Layer)
	}
	prev := -1
	for _, f := range res.Fired {
		at := slices.Index(m.layerNames(), f.Layer)
		if at < prev {
			return fmt.Errorf("Fired goes back to layer %s", f.Layer)
		}
		prev = at
	}
	for li, st := range res.Layers {
		fired, failed, cut := 0, 0, false
		for _, f := range res.Fired {
			if f.Layer != st.Layer {
				continue
			}
			fired++
			if f.Failed {
				failed++
			}
			if s := m.rules[m.idx(f.Layer, f.Scope, f.RuleID)].stop; s == rules.StopLayer || s == rules.StopAll {
				cut = true
			}
		}
		if ended && li == len(res.Layers)-1 && stopOnErr && res.Fired[len(res.Fired)-1].Failed {
			cut = true
		}
		if st.Failed != failed {
			return fmt.Errorf("layer %s: Failed = %d, Fired has %d failures", st.Layer, st.Failed, failed)
		}
		unreached := st.Candidates - st.Skipped - fired
		if unreached < 0 {
			return fmt.Errorf("layer %s: Candidates %d - Skipped %d - fired %d is negative", st.Layer, st.Candidates, st.Skipped, fired)
		}
		if unreached > 0 && !cut {
			return fmt.Errorf("layer %s: %d candidates never reached but no stop cut the layer short", st.Layer, unreached)
		}
	}
	return nil
}

func TestLaw_L39_LayerStatsAccounting(t *testing.T) {
	for _, stopOnErr := range []bool{false, true} {
		t.Run("stopOnErr="+strconv.FormatBool(stopOnErr), func(t *testing.T) {
			var cov coverage
			cfg := rules.DefaultConfig()
			if stopOnErr {
				cfg.OnActionError = rules.StopOnError
			}
			o := genOpts{pStopLayer: 0.2, pStopAll: 0.08, pFail: 0.2, pDefect: 0.05}
			law := refLaw("L39 accounting", o, cfg, 12, &cov, checkAccounting)
			lawtest.Run(t, law, lawtest.WithMinSteps(4000))
			cov.require(t, "skipped", 100)
			cov.require(t, "stop layer", 60)
		})
	}
}

func TestLaw_L39_SpecExample(t *testing.T) {
	// The documented office example: a typo has no candidates, and a rule
	// whose When is false is a skipped candidate.
	m := &lmodel{layers: []lspec{{"all", true}, {"floor", false}}}
	reg := m.registry(rules.DefaultConfig())
	_ = reg.Register("all", "", (&lrule{layer: "all", id: "log", event: "spilled", hasDo: true}).rule())
	_ = reg.Register("floor", "finance", (&lrule{layer: "floor", scope: "finance", id: "mop", event: "spilled", hasWhen: true, hasDo: true}).rule())
	sc := map[string][]string{"floor": {"finance"}}
	res, _ := reg.Process(newLctx(sc), "cofee_spilled")
	if !res.Unmatched() || !slices.Equal(res.Layers, []rules.LayerStats{{Layer: "all"}, {Layer: "floor"}}) {
		t.Errorf("typo: %+v", res)
	}
	res, _ = reg.Process(newLctx(sc), "spilled")
	want := []rules.LayerStats{{Layer: "all", Candidates: 1}, {Layer: "floor", Candidates: 1, Skipped: 1}}
	if !slices.Equal(res.Layers, want) || len(res.Fired) != 1 {
		t.Errorf("real event: %+v", res)
	}
}

// ---------------------------------------------------------------------------
// H35: determinism.
// ---------------------------------------------------------------------------

type twinState struct {
	m    *lmodel
	a, b *rules.Registry[*lctx]
}

func TestLaw_H35_Determinism(t *testing.T) {
	var cov coverage
	o := genOpts{pStopLayer: 0.15, pStopAll: 0.05, pFail: 0.15, pDefect: 0.05}
	events := append(slices.Clone(lawEventPool), "unregistered")
	law := lawtest.Law[*twinState]{
		Name: "H35 determinism",
		Setup: func(r *rand.Rand) *twinState {
			m := &lmodel{layers: genLayers(r, 1, 4)}
			return &twinState{m: m, a: m.registry(rules.DefaultConfig()), b: m.registry(rules.DefaultConfig())}
		},
		Actions: []lawtest.Action[*twinState]{
			{Name: "register", Weight: 5, Run: func(s *twinState, r *rand.Rand) (string, error) {
				lr := genRule(r, s.m, o)
				_ = s.b.Register(lr.layer, lr.scope, lr.rule())
				return "Register " + lr.key(), s.m.register(s.a, lr)
			}},
			{Name: "unregister", Weight: 2, Run: func(s *twinState, r *rand.Rand) (string, error) {
				l, sc, id := s.m.pickTarget(r)
				desc := fmt.Sprintf("Unregister %s/%s/%s", l, sc, id)
				existed := s.m.idx(l, sc, id) >= 0
				if s.b.Unregister(l, sc, id) != existed {
					return desc, errors.New("twin registry disagrees with the model on Unregister")
				}
				return desc, s.m.unregister(s.a, l, sc, id)
			}},
			{Name: "process", Weight: 6, Run: func(s *twinState, r *rand.Rand) (string, error) {
				scopes, ev := genScopes(r, s.m), lawtest.Pick(r, events)
				desc := fmt.Sprintf("Process(scopes %v, %s)", scopes, ev)
				ca, cb := newLctx(scopes), newLctx(scopes)
				ra1, ea1 := s.a.Process(ca, ev)
				rb, eb := s.b.Process(cb, ev)
				if !slices.Equal(ra1.Fired, rb.Fired) || !slices.Equal(ra1.Layers, rb.Layers) || ra1.Stopped != rb.Stopped ||
					fmt.Sprint(ea1) != fmt.Sprint(eb) || !slices.Equal(ca.log, cb.log) {
					return desc, errors.New("two registries built by the same calls disagree")
				}
				// The same registry, asked again, gives the same answer; and the
				// caller's copy of a Result is its own: scribbling on it changes nothing.
				for i := range ra1.Layers {
					ra1.Layers[i].Candidates = -1
				}
				for i := range ra1.Fired {
					ra1.Fired[i].RuleID = "scribble"
				}
				for range 3 {
					c2 := newLctx(scopes)
					ra2, ea2 := s.a.Process(c2, ev)
					if !slices.Equal(ra2.Fired, rb.Fired) || !slices.Equal(ra2.Layers, rb.Layers) || ra2.Stopped != rb.Stopped ||
						fmt.Sprint(ea2) != fmt.Sprint(eb) || !slices.Equal(c2.log, cb.log) {
						return desc, errors.New("repeating Process on the same registry changed the outcome")
					}
					for i := range ra2.Layers {
						ra2.Layers[i].Candidates = -2
					}
				}
				if len(rb.Fired) > 1 {
					cov.hit("multi")
				}
				return desc, nil
			}},
		},
	}
	lawtest.Run(t, law, lawtest.WithMinSteps(4000))
	cov.require(t, "multi", 100)
}

// ---------------------------------------------------------------------------
// H36: hooks, logger and clock never change outcomes.
// ---------------------------------------------------------------------------

type observedState struct {
	m            *lmodel
	plain, seen  *rules.Registry[*lctx]
	logBuf       *lockedBuf
	order        []string // hook delivery order, shared by two chained Hooks
	regEvents    []rules.RegisterEvent
	unregEvents  []rules.UnregisterEvent
	procResults  []rules.Result
	procErrs     []error
	durations    []time.Duration
	clockReads   []time.Time
	clockNow     time.Time
	clockRand    *rand.Rand
	clockEnabled bool
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}
func (l *lockedBuf) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }
func (l *lockedBuf) lines(substr string) int {
	n := 0
	for _, ln := range strings.Split(l.String(), "\n") {
		if strings.Contains(ln, substr) {
			n++
		}
	}
	return n
}

func TestLaw_H36_ObserversNeverChangeOutcomes(t *testing.T) {
	var cov coverage
	o := genOpts{pStopLayer: 0.15, pStopAll: 0.05, pFail: 0.15, pDefect: 0.15}
	events := append(slices.Clone(lawEventPool), "unregistered")
	law := lawtest.Law[*observedState]{
		Name: "H36 observers",
		Setup: func(r *rand.Rand) *observedState {
			m := &lmodel{layers: genLayers(r, 1, 4)}
			s := &observedState{m: m, plain: m.registry(rules.DefaultConfig()), seen: m.registry(rules.DefaultConfig()),
				logBuf: &lockedBuf{}, clockNow: time.Unix(1000, 0), clockRand: rand.New(rand.NewSource(r.Int63())), clockEnabled: true}
			s.seen.SetLogger(slog.New(slog.NewTextHandler(s.logBuf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			s.seen.SetClock(func() time.Time {
				s.clockNow = s.clockNow.Add(time.Duration(s.clockRand.Intn(8)-2) * time.Millisecond) // sometimes backwards
				s.clockReads = append(s.clockReads, s.clockNow)
				return s.clockNow
			})
			// Two chained Hooks values, one with nil fields, must run in the order given.
			s.seen.Observe(rules.Hooks{
				OnProcess: func(res rules.Result, err error) {
					s.order = append(s.order, "A.process")
					s.procResults = append(s.procResults, res)
					s.procErrs = append(s.procErrs, err)
				},
				OnProcessDone: func(d time.Duration) { s.order = append(s.order, "A.done"); s.durations = append(s.durations, d) },
				OnRegister: func(e rules.RegisterEvent) {
					s.order = append(s.order, "A.register")
					s.regEvents = append(s.regEvents, e)
				},
				OnUnregister: func(e rules.UnregisterEvent) {
					s.order = append(s.order, "A.unregister")
					s.unregEvents = append(s.unregEvents, e)
				},
			})
			s.seen.Observe(rules.Hooks{})
			s.seen.Observe(rules.Hooks{
				OnProcess:    func(rules.Result, error) { s.order = append(s.order, "B.process") },
				OnRegister:   func(rules.RegisterEvent) { s.order = append(s.order, "B.register") },
				OnUnregister: func(rules.UnregisterEvent) { s.order = append(s.order, "B.unregister") },
			})
			return s
		},
		Actions: []lawtest.Action[*observedState]{
			{Name: "register", Weight: 5, Run: func(s *observedState, r *rand.Rand) (string, error) {
				lr := genRule(r, s.m, o)
				reads, ordBefore, debugBefore := len(s.clockReads), len(s.order), s.logBuf.lines("rule registered")
				want := s.m.wantRegister(lr)
				errPlain := s.plain.Register(lr.layer, lr.scope, lr.rule())
				errSeen := s.seen.Register(lr.layer, lr.scope, lr.rule())
				desc := "Register " + lr.key()
				if (errPlain == nil) != (errSeen == nil) || fmt.Sprint(errPlain) != fmt.Sprint(errSeen) {
					return desc, fmt.Errorf("observed registry returned %v, plain %v", errSeen, errPlain)
				}
				if !errors.Is(errSeen, want) && !(want == nil && errSeen == nil) {
					return desc, fmt.Errorf("error %v, want %v", errSeen, want)
				}
				if want == nil {
					s.m.rules = append(s.m.rules, lr)
				}
				if len(s.clockReads) != reads {
					return desc, errors.New("Register read the clock")
				}
				if got := s.order[ordBefore:]; !slices.Equal(got, []string{"A.register", "B.register"}) {
					return desc, fmt.Errorf("hook order %v, want A then B exactly once each (failures included)", got)
				}
				ev := s.regEvents[len(s.regEvents)-1]
				if ev.Layer != lr.layer || ev.Scope != lr.scope || ev.RuleID != lr.id || ev.Err != errSeen || ev.Count != s.seen.RuleCount(lr.layer) {
					return desc, fmt.Errorf("RegisterEvent %+v does not describe the call (err %v, count %d)", ev, errSeen, s.seen.RuleCount(lr.layer))
				}
				wantLines := 0
				if want == nil {
					wantLines = 1 // a failed Register logs nothing
				}
				if got := s.logBuf.lines("rule registered") - debugBefore; got != wantLines {
					return desc, fmt.Errorf("%d Register log lines, want %d", got, wantLines)
				}
				return desc, nil
			}},
			{Name: "unregister", Weight: 2, Run: func(s *observedState, r *rand.Rand) (string, error) {
				l, sc, id := s.m.pickTarget(r)
				reads, ordBefore, logBefore := len(s.clockReads), len(s.order), s.logBuf.lines("rule unregistered")
				i := s.m.idx(l, sc, id)
				p := s.plain.Unregister(l, sc, id)
				o := s.seen.Unregister(l, sc, id)
				desc := fmt.Sprintf("Unregister %s/%s/%s", l, sc, id)
				if p != o || o != (i >= 0) {
					return desc, fmt.Errorf("observed returned %v, plain %v, model says existed %v", o, p, i >= 0)
				}
				if i >= 0 {
					s.m.rules = slices.Delete(s.m.rules, i, i+1)
				}
				if len(s.clockReads) != reads {
					return desc, errors.New("Unregister read the clock")
				}
				if got := s.order[ordBefore:]; !slices.Equal(got, []string{"A.unregister", "B.unregister"}) {
					return desc, fmt.Errorf("hook order %v", got)
				}
				ev := s.unregEvents[len(s.unregEvents)-1]
				if ev.Removed != o || ev.Count != s.seen.RuleCount(l) || ev.Layer != l || ev.RuleID != id {
					return desc, fmt.Errorf("UnregisterEvent %+v vs returned %v", ev, o)
				}
				if got := s.logBuf.lines("rule unregistered") - logBefore; got != 1 {
					return desc, fmt.Errorf("%d Unregister log lines, want 1", got)
				}
				return desc, nil
			}},
			{Name: "process", Weight: 6, Run: func(s *observedState, r *rand.Rand) (string, error) {
				scopes, ev := genScopes(r, s.m), lawtest.Pick(r, events)
				desc := fmt.Sprintf("Process(scopes %v, %s)", scopes, ev)
				reads, ordBefore := len(s.clockReads), len(s.order)
				logProcessed, logWarn := s.logBuf.lines("rules: processed"), s.logBuf.lines("rules: process failed")
				cp, cs := newLctx(scopes), newLctx(scopes)
				resP, errP := s.plain.Process(cp, ev)
				resS, errS := s.seen.Process(cs, ev)
				if !slices.Equal(resP.Fired, resS.Fired) || !slices.Equal(resP.Layers, resS.Layers) || resP.Stopped != resS.Stopped ||
					fmt.Sprint(errP) != fmt.Sprint(errS) || !slices.Equal(cp.log, cs.log) {
					return desc, errors.New("observers changed the outcome of Process")
				}
				if _, _, err := s.m.check(s.plain, scopes, ev, false); err != nil {
					return desc, fmt.Errorf("plain registry vs model: %w", err)
				}
				if n := len(s.clockReads) - reads; n != 2 {
					return desc, fmt.Errorf("clock read %d times, want 2 per Process", n)
				}
				last := len(s.procResults) - 1
				if !slices.Equal(s.procResults[last].Fired, resS.Fired) || s.procErrs[last] != errS {
					return desc, errors.New("OnProcess did not receive what Process returned")
				}
				if want := max(s.clockReads[len(s.clockReads)-1].Sub(s.clockReads[len(s.clockReads)-2]), 0); s.durations[len(s.durations)-1] != want {
					return desc, fmt.Errorf("OnProcessDone got %v, want %v (floored at 0)", s.durations[len(s.durations)-1], want)
				} else if want == 0 {
					cov.hit("zero duration")
				}
				if got := s.order[ordBefore:]; !slices.Equal(got, []string{"A.process", "B.process", "A.done"}) {
					return desc, fmt.Errorf("hook order %v, want A.process B.process A.done", got)
				}
				if s.logBuf.lines("rules: processed")-logProcessed != 1 {
					return desc, errors.New("want exactly one Debug summary per Process")
				}
				wantWarn := 0
				if errS != nil {
					wantWarn = 1
				}
				if s.logBuf.lines("rules: process failed")-logWarn != wantWarn {
					return desc, fmt.Errorf("want %d Warn lines for error %v", wantWarn, errS)
				}
				return desc, nil
			}},
		},
		Invariants: []func(s *observedState) error{
			func(s *observedState) error {
				for _, ls := range s.m.layers {
					if a, b := s.plain.RuleCount(ls.name), s.seen.RuleCount(ls.name); a != b || a != s.m.count(ls.name) {
						return fmt.Errorf("RuleCount(%s): plain %d observed %d model %d", ls.name, a, b, s.m.count(ls.name))
					}
				}
				return nil
			},
		},
	}
	lawtest.Run(t, law, lawtest.WithMinSteps(4000))
	cov.require(t, "zero duration", 20)
}

func TestLaw_H36_ObserverConfiguration(t *testing.T) {
	t.Run("SetLogger(nil) is ignored and the default logger is silent", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"L", true}}}
		reg := m.registry(rules.DefaultConfig())
		buf := &lockedBuf{}
		reg.SetLogger(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
		reg.SetLogger(nil)
		_ = reg.Register("L", "", rules.Rule[*lctx]{ID: "x", Event: "e"})
		if buf.lines("rule registered") != 1 {
			t.Errorf("SetLogger(nil) replaced the logger: %q", buf.String())
		}
	})
	t.Run("SetClock(nil) stops reading and timing", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"L", true}}}
		reg := m.registry(rules.DefaultConfig())
		reads, done := 0, 0
		reg.Observe(rules.Hooks{OnProcessDone: func(time.Duration) { done++ }})
		reg.SetClock(func() time.Time { reads++; return time.Unix(0, 0) })
		_, _ = reg.Process(newLctx(nil), "e")
		reg.SetClock(nil)
		_, _ = reg.Process(newLctx(nil), "e")
		if reads != 2 || done != 1 {
			t.Errorf("reads %d done %d, want 2 and 1", reads, done)
		}
	})
	t.Run("a hook added later applies from the next call only", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"L", true}}}
		reg := m.registry(rules.DefaultConfig())
		n := 0
		_, _ = reg.Process(newLctx(nil), "e")
		reg.Observe(rules.Hooks{OnProcess: func(rules.Result, error) { n++ }})
		if n != 0 {
			t.Fatal("hook ran retroactively")
		}
		_, _ = reg.Process(newLctx(nil), "e")
		if n != 1 {
			t.Errorf("hook ran %d times", n)
		}
	})
}

// ---------------------------------------------------------------------------
// L35: NewRegistry.
// ---------------------------------------------------------------------------

func TestLaw_L35_NewRegistryValidatesLayers(t *testing.T) {
	names := []string{"", "a", "b", "c"}
	r := rand.New(rand.NewSource(35))
	bad, good := 0, 0
	for range 600 {
		n := r.Intn(6)
		var in []string
		layers := make([]rules.Layer[*lctx], n)
		for i := range layers {
			layers[i].Name = names[r.Intn(len(names))]
			in = append(in, layers[i].Name)
		}
		want := false
		for i, nm := range in {
			if nm == "" || slices.Contains(in[:i], nm) {
				want = true
			}
		}
		reg, err := rules.NewRegistry(rules.DefaultConfig(), layers...)
		if want {
			bad++
			if !errors.Is(err, rules.ErrInvalidLayer) || reg != nil {
				t.Fatalf("layers %q: err %v reg %v, want ErrInvalidLayer and no registry", in, err, reg)
			}
			continue
		}
		good++
		if err != nil || !slices.Equal(reg.Layers(), in) && !(len(in) == 0 && len(reg.Layers()) == 0) {
			t.Fatalf("layers %q: err %v Layers() %v", in, err, reg.Layers())
		}
	}
	if bad < 100 || good < 50 {
		t.Fatalf("generator reached %d invalid and %d valid layer lists", bad, good)
	}
}

func TestLaw_L35_NewRegistryIsolatesItselfFromTheCaller(t *testing.T) {
	layers := []rules.Layer[*lctx]{{Name: "a"}, {Name: "b"}}
	reg, err := rules.NewRegistry(rules.Config{}, layers...)
	if err != nil {
		t.Fatal(err)
	}
	layers[0].Name = "changed"
	got := reg.Layers()
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Fatalf("Layers() followed the caller's slice: %v", got)
	}
	got[0] = "scribble"
	if !slices.Equal(reg.Layers(), []string{"a", "b"}) {
		t.Fatal("Layers() returned the registry's own slice, not a fresh one")
	}
	if err := reg.Register("a", "", rules.Rule[*lctx]{ID: "x", Event: "e"}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("changed", "", rules.Rule[*lctx]{ID: "x", Event: "e"}); !errors.Is(err, rules.ErrUnknownLayer) {
		t.Fatalf("Register into the caller's renamed layer: %v", err)
	}
}

func TestLaw_L35_ZeroConfigIsValidAndMeansContinue(t *testing.T) {
	if err := (rules.Config{}).Validate(); err != nil {
		t.Fatalf("zero Config invalid: %v", err)
	}
	if err := rules.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig invalid: %v", err)
	}
	if got := rules.DefaultConfig().OnActionError; got != rules.ContinueOnError {
		t.Fatalf("default OnActionError = %q", got)
	}
	// Identical rules under Config{} and DefaultConfig() behave identically,
	// and differently from the stop policy.
	run := func(cfg rules.Config) (rules.Result, []string) {
		m := &lmodel{layers: []lspec{{"L", true}}}
		reg := m.registry(cfg)
		boom := errors.New("boom")
		_ = reg.Register("L", "", (&lrule{layer: "L", id: "bad", event: "e", prio: 0, hasDo: true, fail: boom}).rule())
		_ = reg.Register("L", "", (&lrule{layer: "L", id: "good", event: "e", prio: 1, hasDo: true}).rule())
		c := newLctx(nil)
		res, _ := reg.Process(c, "e")
		return res, c.log
	}
	zero, zlog := run(rules.Config{})
	def, dlog := run(rules.DefaultConfig())
	stop, slog_ := run(rules.Config{OnActionError: rules.StopOnError})
	if !slices.Equal(zero.Fired, def.Fired) || !slices.Equal(zlog, dlog) || len(zlog) != 2 {
		t.Errorf("zero %v default %v", zlog, dlog)
	}
	if len(slog_) != 1 || len(stop.Fired) != 1 {
		t.Errorf("stop policy ran %v", slog_)
	}
	// Any other value is invalid and NewRegistry refuses it, with ErrInvalidConfig.
	for _, bad := range []string{"Continue", "STOP", "halt", " ", "continue "} {
		cfg := rules.Config{OnActionError: bad}
		if err := cfg.Validate(); !errors.Is(err, rules.ErrInvalidConfig) {
			t.Errorf("Validate(%q) = %v", bad, err)
		}
		if reg, err := rules.NewRegistry[*lctx](cfg, rules.Layer[*lctx]{Name: "ok"}); !errors.Is(err, rules.ErrInvalidConfig) || reg != nil {
			t.Errorf("NewRegistry(%q) = %v, %v", bad, reg, err)
		}
	}
}

// ---------------------------------------------------------------------------
// L36: Register errors.
// ---------------------------------------------------------------------------

func TestLaw_L36_RegisterErrors(t *testing.T) {
	m := &lmodel{layers: []lspec{{"all", true}, {"grp", false}, {"other", false}}}
	reg := m.registry(rules.DefaultConfig())
	var events []rules.RegisterEvent
	reg.Observe(rules.Hooks{OnRegister: func(e rules.RegisterEvent) { events = append(events, e) }})
	buf := &lockedBuf{}
	reg.SetLogger(slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug})))

	ok := func(layer, scope, id string) rules.Rule[*lctx] {
		return (&lrule{layer: layer, scope: scope, id: id, event: "e", hasDo: true}).rule()
	}
	if err := reg.Register("grp", "x", ok("grp", "x", "r")); err != nil {
		t.Fatal(err)
	}
	if err := reg.Register("all", "", ok("all", "", "u")); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name         string
		layer, scope string
		rule         rules.Rule[*lctx]
		want         error
		count        int // Count the event must carry
	}{
		{"unknown layer", "nope", "", ok("nope", "", "z"), rules.ErrUnknownLayer, 0},
		{"unknown layer beats an empty id", "nope", "", rules.Rule[*lctx]{}, rules.ErrUnknownLayer, 0},
		{"empty layer name", "", "", ok("", "", "z"), rules.ErrUnknownLayer, 0},
		{"empty ID", "all", "", rules.Rule[*lctx]{Event: "e"}, rules.ErrInvalidRule, 1},
		{"empty Event", "all", "", rules.Rule[*lctx]{ID: "z"}, rules.ErrInvalidRule, 1},
		{"unknown Stop", "all", "", rules.Rule[*lctx]{ID: "z", Event: "e", Stop: "halt"}, rules.ErrInvalidRule, 1},
		{"Stop is case sensitive", "all", "", rules.Rule[*lctx]{ID: "z", Event: "e", Stop: "ALL"}, rules.ErrInvalidRule, 1},
		{"scope on a universal layer", "all", "x", ok("all", "x", "z"), rules.ErrInvalidRule, 1},
		{"duplicate in a scoped layer", "grp", "x", ok("grp", "x", "r"), rules.ErrDuplicateRule, 1},
		{"duplicate in a universal layer", "all", "", ok("all", "", "u"), rules.ErrDuplicateRule, 1},
		{"duplicate ID under another event", "grp", "x", rules.Rule[*lctx]{ID: "r", Event: "different"}, rules.ErrDuplicateRule, 1},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			before := map[string]int{}
			for _, ls := range m.layers {
				before[ls.name] = reg.RuleCount(ls.name)
			}
			c0 := newLctx(map[string][]string{"grp": {"x"}})
			r0, _ := reg.Process(c0, "e")
			nEvents, logBefore := len(events), buf.lines("rule registered")

			err := reg.Register(tc.layer, tc.scope, tc.rule)
			if !errors.Is(err, tc.want) {
				t.Fatalf("Register = %v, want %v", err, tc.want)
			}
			for _, other := range []error{rules.ErrUnknownLayer, rules.ErrInvalidRule, rules.ErrDuplicateRule} {
				if other != tc.want && errors.Is(err, other) {
					t.Errorf("error also matches %v", other)
				}
			}
			for name, n := range before { // nothing changed
				if reg.RuleCount(name) != n {
					t.Errorf("RuleCount(%s) changed to %d", name, reg.RuleCount(name))
				}
			}
			c1 := newLctx(map[string][]string{"grp": {"x"}})
			r1, _ := reg.Process(c1, "e")
			if !slices.Equal(c0.log, c1.log) || !slices.Equal(r0.Fired, r1.Fired) {
				t.Errorf("a failed Register changed what Process does: %v -> %v", c0.log, c1.log)
			}
			if len(events) != nEvents+1 { // but the hook fires, with the error
				t.Fatalf("OnRegister ran %d times, want 1", len(events)-nEvents)
			}
			if ev := events[len(events)-1]; !errors.Is(ev.Err, tc.want) || ev.Count != tc.count || ev.Layer != tc.layer || ev.Scope != tc.scope || ev.RuleID != tc.rule.ID {
				t.Errorf("event %+v, want Err %v Count %d", ev, tc.want, tc.count)
			}
			if buf.lines("rule registered") != logBefore {
				t.Error("a failed Register must log nothing")
			}
		})
	}

	t.Run("a duplicate does not replace the original", func(t *testing.T) {
		m2 := &lmodel{layers: []lspec{{"L", true}}}
		r2 := m2.registry(rules.DefaultConfig())
		first := &lrule{layer: "L", id: "same", event: "e", prio: 5, hasDo: true}
		dup := &lrule{layer: "L", id: "same", event: "e", prio: -5, stop: rules.StopAll}
		if err := r2.Register("L", "", first.rule()); err != nil {
			t.Fatal(err)
		}
		if err := r2.Register("L", "", dup.rule()); !errors.Is(err, rules.ErrDuplicateRule) {
			t.Fatal(err)
		}
		c := newLctx(nil)
		res, _ := r2.Process(c, "e")
		if !slices.Equal(c.log, []string{"L//same"}) || res.Stopped != rules.StopNone {
			t.Errorf("the duplicate leaked in: ran %v stopped %q", c.log, res.Stopped)
		}
	})

	t.Run("the same ID is fine in another scope, layer or after removal", func(t *testing.T) {
		m2 := &lmodel{layers: []lspec{{"A", false}, {"B", false}}}
		r2 := m2.registry(rules.DefaultConfig())
		for _, at := range [][2]string{{"A", "x"}, {"A", "y"}, {"B", "x"}, {"A", ""}, {"B", ""}} {
			if err := r2.Register(at[0], at[1], ok(at[0], at[1], "same")); err != nil {
				t.Errorf("Register same ID at %v: %v", at, err)
			}
		}
		if r2.RuleCount("A") != 3 || r2.RuleCount("B") != 2 {
			t.Errorf("counts %d %d", r2.RuleCount("A"), r2.RuleCount("B"))
		}
		if !r2.Unregister("A", "x", "same") {
			t.Fatal("unregister")
		}
		if err := r2.Register("A", "x", ok("A", "x", "same")); err != nil {
			t.Errorf("re-register after removal: %v", err)
		}
	})

	t.Run("scoped layers accept the empty scope", func(t *testing.T) {
		if err := reg.Register("other", "", ok("other", "", "empty")); err != nil {
			t.Errorf("empty scope in a scoped layer: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// L37: Unregister.
// ---------------------------------------------------------------------------

func TestLaw_L37_UnregisterRemovesOnlyTheTarget(t *testing.T) {
	var cov coverage
	// Model-based coverage of Unregister comes from H27; this law hammers it:
	// many rules sharing IDs, so a sloppy match (by ID alone, by event alone)
	// would remove a neighbour.
	law := lawtest.Law[*refState]{
		Name: "L37 unregister",
		Setup: func(r *rand.Rand) *refState {
			m := &lmodel{layers: genLayers(r, 2, 3)}
			s := &refState{m: m, reg: m.registry(rules.DefaultConfig())}
			for range 12 {
				if err := m.register(s.reg, genRule(r, m, genOpts{})); err != nil {
					panic(err)
				}
			}
			return s
		},
		Actions: []lawtest.Action[*refState]{
			{Name: "unregister", Weight: 4, Run: func(s *refState, r *rand.Rand) (string, error) {
				l, sc, id := s.m.pickTarget(r)
				existed := s.m.idx(l, sc, id) >= 0
				desc := fmt.Sprintf("Unregister(%s, %q, %s)", l, sc, id)
				if err := s.m.unregister(s.reg, l, sc, id); err != nil {
					return desc, err
				}
				if existed {
					cov.hit("removed")
					// Second time: false, and nothing else moves.
					if s.reg.Unregister(l, sc, id) {
						return desc, errors.New("the second Unregister returned true")
					}
				} else {
					cov.hit("missing")
				}
				return desc, s.allMatch(r)
			}},
			{Name: "register", Weight: 3, Run: func(s *refState, r *rand.Rand) (string, error) {
				lr := genRule(r, s.m, genOpts{})
				return "Register " + lr.key(), s.m.register(s.reg, lr)
			}},
		},
	}
	lawtest.Run(t, law, lawtest.WithMinSteps(3000))
	cov.require(t, "removed", 300)
	cov.require(t, "missing", 100)
}

// allMatch checks every event under a random context against the model, so a
// removal that hit the wrong rule shows as a different walk.
func (s *refState) allMatch(r *rand.Rand) error {
	for _, ev := range lawEventPool {
		if _, _, err := s.m.check(s.reg, genScopes(r, s.m), ev, false); err != nil {
			return err
		}
	}
	return nil
}

func TestLaw_L37_UnregisterHookAndReRegistration(t *testing.T) {
	m := &lmodel{layers: []lspec{{"L", false}, {"U", true}}}
	reg := m.registry(rules.DefaultConfig())
	var events []rules.UnregisterEvent
	reg.Observe(rules.Hooks{OnUnregister: func(e rules.UnregisterEvent) { events = append(events, e) }})
	add := func(layer, scope, id string, prio int) {
		lr := &lrule{layer: layer, scope: scope, id: id, event: "e", prio: prio, hasDo: true}
		if err := reg.Register(layer, scope, lr.rule()); err != nil {
			t.Fatal(err)
		}
	}
	add("L", "x", "a", 0)
	add("L", "x", "b", 0)
	add("L", "y", "a", 0)
	add("U", "", "a", 0)

	for _, tc := range []struct {
		layer, scope, id string
		want             bool
		count            int
	}{
		{"L", "x", "a", true, 2},
		{"L", "x", "a", false, 2}, // second time
		{"L", "z", "a", false, 2}, // wrong scope
		{"nope", "", "a", false, 0},
		{"U", "x", "a", false, 1}, // a scope on a universal layer was never valid
		{"L", "x", "A", false, 2}, // IDs are case sensitive
	} {
		if got := reg.Unregister(tc.layer, tc.scope, tc.id); got != tc.want {
			t.Errorf("Unregister(%s,%s,%s) = %v, want %v", tc.layer, tc.scope, tc.id, got, tc.want)
		}
		if ev := events[len(events)-1]; ev.Removed != tc.want || ev.Count != tc.count {
			t.Errorf("event %+v, want Removed %v Count %d", ev, tc.want, tc.count)
		}
	}
	c := newLctx(map[string][]string{"L": {"x", "y"}})
	if _, err := reg.Process(c, "e"); err != nil {
		t.Fatal(err)
	}
	if want := []string{"L/x/b", "L/y/a", "U//a"}; !slices.Equal(c.log, want) {
		t.Errorf("after removing L/x/a the walk is %v, want %v", c.log, want)
	}

	// A rule registered again is a new registration: it runs after its tie peers.
	add("L", "x", "a", 0)
	c = newLctx(map[string][]string{"L": {"x"}})
	_, _ = reg.Process(c, "e")
	if want := []string{"L/x/b", "L/x/a", "U//a"}; !slices.Equal(c.log, want) {
		t.Errorf("re-registered walk %v, want %v", c.log, want)
	}
}

// ---------------------------------------------------------------------------
// L38: scope keys.
// ---------------------------------------------------------------------------

func TestLaw_L38_ScopeKeys(t *testing.T) {
	add := func(t *testing.T, reg *rules.Registry[*lctx], layer, scope, id string, prio int) {
		t.Helper()
		lr := &lrule{layer: layer, scope: scope, id: id, event: "e", prio: prio, hasDo: true}
		if err := reg.Register(layer, scope, lr.rule()); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("duplicate keys are dropped and the first position wins", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"g", false}}}
		reg := m.registry(rules.DefaultConfig())
		add(t, reg, "g", "a", "ra", 0)
		add(t, reg, "g", "b", "rb", 0)
		keys := []string{"b", "a", "b", "a", "b"}
		c := newLctx(map[string][]string{"g": keys})
		res, _ := reg.Process(c, "e")
		if want := []string{"g/b/rb", "g/a/ra"}; !slices.Equal(c.log, want) {
			t.Errorf("ran %v, want each rule once, key b first: %v", c.log, want)
		}
		if res.Layers[0].Candidates != 2 {
			t.Errorf("Candidates = %d, want 2 (duplicates counted once)", res.Layers[0].Candidates)
		}
		if !slices.Equal(keys, []string{"b", "a", "b", "a", "b"}) {
			t.Errorf("Process rewrote the caller's key slice: %v", keys)
		}
	})

	t.Run("Scopes is called once per layer reached, per Process", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"u", true}, {"x", false}, {"y", false}}}
		reg := m.registry(rules.DefaultConfig())
		add(t, reg, "x", "k", "rx", 0)
		add(t, reg, "y", "k", "ry", 0)
		for n := 1; n <= 3; n++ {
			c := newLctx(map[string][]string{"x": {"k", "k", "j"}, "y": {"k"}})
			if _, err := reg.Process(c, "e"); err != nil {
				t.Fatal(err)
			}
			if c.scopeCalls["x"] != 1 || c.scopeCalls["y"] != 1 {
				t.Errorf("Process %d: Scopes calls x=%d y=%d, want 1 each", n, c.scopeCalls["x"], c.scopeCalls["y"])
			}
		}
		// An event with no rules still consults Scopes for the layers it walks.
		c := newLctx(nil)
		_, _ = reg.Process(c, "typo")
		if c.scopeCalls["x"] != 1 || c.scopeCalls["y"] != 1 {
			t.Errorf("no-match Process: calls %v", c.scopeCalls)
		}
		// A layer never reached (after StopAll) never asks.
		add2 := &lrule{layer: "u", id: "halt", event: "e", stop: rules.StopAll, hasDo: true}
		_ = reg.Register("u", "", add2.rule())
		c = newLctx(map[string][]string{"x": {"k"}})
		_, _ = reg.Process(c, "e")
		if len(c.scopeCalls) != 0 {
			t.Errorf("Scopes called for layers after StopAll: %v", c.scopeCalls)
		}
	})

	t.Run("Scopes sees changes made by earlier layers' actions", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"first", true}, {"second", false}}}
		reg := m.registry(rules.DefaultConfig())
		add(t, reg, "second", "after", "late", 0)
		add(t, reg, "second", "before", "early", 0)
		_ = reg.Register("first", "", rules.Rule[*lctx]{ID: "retarget", Event: "e", Do: func(c *lctx) error {
			c.scopes["second"] = []string{"after"}
			return nil
		}})
		c := newLctx(map[string][]string{"second": {"before"}})
		if _, err := reg.Process(c, "e"); err != nil {
			t.Fatal(err)
		}
		if want := []string{"second/after/late"}; !slices.Equal(c.log, want) {
			t.Errorf("ran %v, want only the rule under the key set by the earlier layer", c.log)
		}
		// And it is gone for the next context that lacks the earlier layer's effect.
		_ = reg.Unregister("first", "", "retarget")
		c = newLctx(map[string][]string{"second": {"before"}})
		_, _ = reg.Process(c, "e")
		if want := []string{"second/before/early"}; !slices.Equal(c.log, want) {
			t.Errorf("ran %v, want %v", c.log, want)
		}
	})

	t.Run("nil Scopes means the single key empty string", func(t *testing.T) {
		m := &lmodel{layers: []lspec{{"u", true}, {"s", false}}}
		reg := m.registry(rules.DefaultConfig())
		add(t, reg, "u", "", "everyone", 0)
		add(t, reg, "s", "", "blank-scope", 0)
		// Universal: fires whatever the context. Scoped: only if its Scopes returns the empty key.
		for _, tc := range []struct {
			scopes map[string][]string
			want   []string
		}{
			{nil, []string{"u//everyone"}},
			{map[string][]string{"s": {}}, []string{"u//everyone"}},
			{map[string][]string{"s": {"other"}}, []string{"u//everyone"}},
			{map[string][]string{"s": {""}}, []string{"u//everyone", "s//blank-scope"}},
			{map[string][]string{"s": {"x", "", "x", ""}}, []string{"u//everyone", "s//blank-scope"}},
		} {
			c := newLctx(tc.scopes)
			_, _ = reg.Process(c, "e")
			if !slices.Equal(c.log, tc.want) {
				t.Errorf("scopes %v: ran %v, want %v", tc.scopes, c.log, tc.want)
			}
		}
		if c := newLctx(nil); c.scopeCalls["u"] != 0 {
			t.Error("a universal layer has no Scopes to call")
		}
	})
}

// ---------------------------------------------------------------------------
// L40: concurrency and re-entrancy.
// ---------------------------------------------------------------------------

func withTimeout(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(10 * time.Second): // a deadlock guard, not a timing assertion
		t.Fatalf("%s did not finish: deadlock", what)
	}
}

func TestLaw_L40_ParallelRegisterUnregisterProcess(t *testing.T) {
	m := &lmodel{layers: []lspec{{"u", true}, {"g", false}}}
	reg := m.registry(rules.DefaultConfig())
	var fired atomic.Int64
	mk := func(id, event string, prio int) rules.Rule[*lctx] {
		return rules.Rule[*lctx]{ID: id, Event: event, Priority: prio,
			When: func(*lctx) bool { return true },
			Do:   func(*lctx) error { fired.Add(1); return nil }}
	}
	const workers, rounds = 6, 60
	withTimeout(t, "parallel registry use", func() {
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(3)
			go func() { // registrar: a stable rule plus churn
				defer wg.Done()
				for i := range rounds {
					id := fmt.Sprintf("w%d-%d", w, i)
					_ = reg.Register("u", "", mk(id, "e", i%5))
					_ = reg.Register("g", "k", mk(id, "e", i%5))
					if i%2 == 0 {
						reg.Unregister("u", "", id)
					}
				}
			}()
			go func() { // unregistrar racing on the same IDs
				defer wg.Done()
				for i := range rounds {
					id := fmt.Sprintf("w%d-%d", w, i)
					reg.Unregister("g", "k", id)
					_ = reg.RuleCount("g")
				}
			}()
			go func() { // readers
				defer wg.Done()
				for range rounds {
					c := newLctx(map[string][]string{"g": {"k", "k"}})
					res, err := reg.Process(c, "e")
					if err != nil {
						t.Error(err)
						return
					}
					// Within one layer the walk is in priority order, snapshot or not.
					prio := map[string]int{}
					for _, f := range res.Fired {
						round, _ := strconv.Atoi(f.RuleID[strings.LastIndex(f.RuleID, "-")+1:])
						p := round % 5
						if prev, ok := prio[f.Layer]; ok && p < prev {
							t.Errorf("layer %s fired priority %d after %d", f.Layer, p, prev)
							return
						}
						prio[f.Layer] = p
					}
					_ = reg.Layers()
				}
			}()
		}
		wg.Wait()
	})
	// In "u" only the odd rounds survive; in "g" the unregistrar may have run
	// before or after each registration, so the survivors there are unknown
	// but must all be removable exactly once (below).
	if got := reg.RuleCount("u"); got != workers*rounds/2 {
		t.Errorf("RuleCount(u) = %d, want %d", got, workers*rounds/2)
	}
	if fired.Load() == 0 {
		t.Error("no rule ever fired")
	}
	// Every survivor in g really is registered: removing each returns true once.
	removed := 0
	for w := range workers {
		for i := range rounds {
			if reg.Unregister("g", "k", fmt.Sprintf("w%d-%d", w, i)) {
				removed++
			}
		}
	}
	if left := reg.RuleCount("g"); left != 0 {
		t.Errorf("RuleCount(g) = %d after removing every survivor (%d removed)", left, removed)
	}
}

func TestLaw_L40_ActionsMayRegisterAndUnregister(t *testing.T) {
	m := &lmodel{layers: []lspec{{"one", true}, {"two", true}}}
	newReg := func() (*rules.Registry[*lctx], *[]string) {
		reg := m.registry(rules.DefaultConfig())
		return reg, new([]string)
	}
	mkLog := func(log *[]string, id string) func(*lctx) error {
		return func(*lctx) error { *log = append(*log, id); return nil }
	}

	t.Run("registration in the layer being walked applies from the next Process", func(t *testing.T) {
		reg, log := newReg()
		var reregister func(*lctx) error
		reregister = func(*lctx) error {
			*log = append(*log, "spawner")
			return reg.Register("one", "", rules.Rule[*lctx]{ID: "child", Event: "e", Priority: 1, Do: mkLog(log, "child")})
		}
		_ = reg.Register("one", "", rules.Rule[*lctx]{ID: "spawner", Event: "e", Do: func(c *lctx) error { return reregister(c) }})
		withTimeout(t, "Register from an action", func() {
			if _, err := reg.Process(newLctx(nil), "e"); err != nil {
				t.Error(err)
			}
		})
		if !slices.Equal(*log, []string{"spawner"}) {
			t.Fatalf("first Process ran %v: the child must not run yet", *log)
		}
		*log = nil
		reregister = func(*lctx) error { *log = append(*log, "spawner"); return nil }
		withTimeout(t, "second Process", func() { _, _ = reg.Process(newLctx(nil), "e") })
		if !slices.Equal(*log, []string{"spawner", "child"}) {
			t.Errorf("second Process ran %v, want the child now", *log)
		}
		if reg.RuleCount("one") != 2 {
			t.Errorf("RuleCount = %d", reg.RuleCount("one"))
		}
	})

	t.Run("removal in the layer being walked still runs from the snapshot, then is gone", func(t *testing.T) {
		reg, log := newReg()
		_ = reg.Register("one", "", rules.Rule[*lctx]{ID: "killer", Event: "e", Do: func(*lctx) error {
			*log = append(*log, "killer")
			reg.Unregister("one", "", "victim")
			reg.Unregister("one", "", "killer")
			return nil
		}})
		_ = reg.Register("one", "", rules.Rule[*lctx]{ID: "victim", Event: "e", Priority: 1, Do: mkLog(log, "victim")})
		withTimeout(t, "Unregister from an action", func() { _, _ = reg.Process(newLctx(nil), "e") })
		if !slices.Equal(*log, []string{"killer", "victim"}) {
			t.Fatalf("first Process ran %v", *log)
		}
		*log = nil
		_, _ = reg.Process(newLctx(nil), "e")
		if len(*log) != 0 || reg.RuleCount("one") != 0 {
			t.Errorf("second Process ran %v, RuleCount %d", *log, reg.RuleCount("one"))
		}
	})

	t.Run("a rule added to a later layer is seen when that layer is reached", func(t *testing.T) {
		reg, log := newReg()
		_ = reg.Register("one", "", rules.Rule[*lctx]{ID: "spawner", Event: "e", Do: func(*lctx) error {
			_ = reg.Unregister("two", "", "late")
			return reg.Register("two", "", rules.Rule[*lctx]{ID: "late", Event: "e", Do: mkLog(log, "late")})
		}})
		withTimeout(t, "Process", func() { _, _ = reg.Process(newLctx(nil), "e") })
		if !slices.Equal(*log, []string{"late"}) {
			t.Errorf("ran %v: each layer's rules are read when the layer is reached", *log)
		}
	})

	t.Run("a nested Process from an action completes even with a writer waiting", func(t *testing.T) {
		reg, log := newReg()
		var depth atomic.Int32
		_ = reg.Register("one", "", rules.Rule[*lctx]{ID: "outer", Event: "outer", Do: func(c *lctx) error {
			_, err := reg.Process(newLctx(nil), "inner") // must not deadlock against the writers below
			return err
		}})
		_ = reg.Register("two", "", rules.Rule[*lctx]{ID: "inner", Event: "inner", Do: func(*lctx) error { depth.Add(1); return nil }})
		_ = log
		withTimeout(t, "nested Process under write pressure", func() {
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; ; i++ {
					select {
					case <-stop:
						return
					default:
					}
					id := strconv.Itoa(i % 3)
					_ = reg.Register("two", "", rules.Rule[*lctx]{ID: id, Event: "x"})
					reg.Unregister("two", "", id)
				}
			}()
			for range 200 {
				if _, err := reg.Process(newLctx(nil), "outer"); err != nil {
					t.Error(err)
				}
			}
			close(stop)
			wg.Wait()
		})
		if depth.Load() != 200 {
			t.Errorf("inner ran %d times, want 200", depth.Load())
		}
	})
}

func TestLaw_L40_HookSnapshotsArriveInOrder(t *testing.T) {
	m := &lmodel{layers: []lspec{{"L", true}}}
	reg := m.registry(rules.DefaultConfig())
	type ev struct {
		kind  string // "reg-ok", "reg-fail", "unreg-ok", "unreg-miss"
		count int
	}
	var events []ev // hooks are serialised by the registry: no lock here, -race checks the claim
	reg.Observe(rules.Hooks{
		OnRegister: func(e rules.RegisterEvent) {
			runtime.Gosched() // widen the window in which an unserialised delivery would reorder
			k := "reg-ok"
			if e.Err != nil {
				k = "reg-fail"
			}
			events = append(events, ev{k, e.Count})
		},
		OnUnregister: func(e rules.UnregisterEvent) {
			runtime.Gosched()
			k := "unreg-ok"
			if !e.Removed {
				k = "unreg-miss"
			}
			events = append(events, ev{k, e.Count})
		},
	})
	const workers, rounds = 8, 80
	withTimeout(t, "concurrent registration", func() {
		var wg sync.WaitGroup
		for w := range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := range rounds {
					id := fmt.Sprintf("%d-%d", w, i)
					lr := &lrule{layer: "L", id: id, event: "e"}
					_ = reg.Register("L", "", lr.rule())
					if i%3 == 0 {
						_ = reg.Register("L", "", lr.rule()) // duplicate: fails
					}
					if i%2 == 0 {
						reg.Unregister("L", "", id)
						reg.Unregister("L", "", id) // miss
					}
				}
			}()
		}
		wg.Wait()
	})
	count, kinds := 0, map[string]int{}
	for i, e := range events {
		kinds[e.kind]++
		switch e.kind {
		case "reg-ok":
			count++
		case "unreg-ok":
			count--
		}
		if e.count != count {
			t.Fatalf("event %d (%s): Count %d, but the events before it imply %d", i, e.kind, e.count, count)
		}
	}
	if count != reg.RuleCount("L") {
		t.Errorf("replayed count %d != RuleCount %d", count, reg.RuleCount("L"))
	}
	for _, k := range []string{"reg-ok", "reg-fail", "unreg-ok", "unreg-miss"} {
		if kinds[k] == 0 {
			t.Errorf("no %s events seen", k)
		}
	}
}

func TestLaw_L40_ObserversAndConfigurationRaceFree(t *testing.T) {
	m := &lmodel{layers: []lspec{{"L", true}}}
	reg := m.registry(rules.DefaultConfig())
	_ = reg.Register("L", "", (&lrule{layer: "L", id: "x", event: "e", hasDo: true}).rule())
	var clockMu sync.Mutex
	now := time.Unix(0, 0)
	clock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); now = now.Add(time.Microsecond); return now }
	var n atomic.Int64
	withTimeout(t, "observer churn", func() {
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				for range 100 {
					_, _ = reg.Process(newLctx(nil), "e")
				}
			}()
			go func() {
				defer wg.Done()
				for range 50 {
					reg.Observe(rules.Hooks{OnProcess: func(rules.Result, error) { n.Add(1) }})
					reg.SetLogger(slog.New(slog.DiscardHandler))
					reg.SetClock(clock)
					reg.SetClock(nil)
				}
			}()
		}
		wg.Wait()
	})
	if n.Load() == 0 {
		t.Error("no observer ever ran")
	}
}

// Compile-time check that the laws exercise the documented public types.
var _ logic.Condition[*lctx] = rules.Rule[*lctx]{}.When

func TestLaw_H27_LargeTieGroupsKeepRegistrationOrder(t *testing.T) {
	// The generators above keep groups small (a sort may be stable by accident
	// on a handful of items). Here hundreds of rules share a few priorities
	// and scope keys; the model orders them by (priority, key position,
	// registration order) and the registry must agree, across interleaved
	// removals that leave gaps.
	r := rand.New(rand.NewSource(27))
	m := &lmodel{layers: []lspec{{"u", true}, {"g", false}}}
	reg := m.registry(rules.DefaultConfig())
	for i := range 400 {
		layer, scope := "u", ""
		if r.Intn(3) > 0 {
			layer, scope = "g", lawtest.Pick(r, []string{"a", "b", "c"})
		}
		lr := &lrule{layer: layer, scope: scope, id: "n" + strconv.Itoa(i), event: "e", prio: r.Intn(3), hasDo: true}
		if err := m.register(reg, lr); err != nil {
			t.Fatal(err)
		}
		if i%7 == 3 {
			x := lawtest.Pick(r, m.rules)
			if err := m.unregister(reg, x.layer, x.scope, x.id); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, scopes := range []map[string][]string{{"g": {"a", "b", "c"}}, {"g": {"c", "a"}}, {"g": {"b", "b", "a", "b"}}, nil} {
		res, _, err := m.check(reg, scopes, "e", false)
		if err != nil {
			t.Fatalf("scopes %v: %v", scopes, err)
		}
		if len(res.Fired) < 50 {
			t.Fatalf("scopes %v fired only %d rules", scopes, len(res.Fired))
		}
	}
}
