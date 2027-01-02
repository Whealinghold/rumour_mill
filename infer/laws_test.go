package infer_test

// Law tests for the infer package. Each law is named TestLaw_<ID>_<Name>;
// the IDs come from the project's law list (H = behaviour, L = implementation;
// X1 is the expired-derived-fact law added by this package's owner).
//
// Shared pieces: a seeded scenario generator (rules, config, store floor), a
// world (engine + store + tick), an independent oracle for one inference pass,
// and "twin" helpers that run two worlds in lockstep.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Whealinghold/rumour_mill/infer"
	"github.com/Whealinghold/rumour_mill/internal/lawtest"
	"github.com/Whealinghold/rumour_mill/knowledge"
)

// ---------------------------------------------------------------------------
// Vocabulary and generators. All names are invented and neutral.

var (
	lwObsTypes  = []string{"t0", "t1", "t2"}
	lwProdTypes = []string{"p0", "p1"}
	lwAllTypes  = []string{"t0", "t1", "t2", "p0", "p1"}
	lwSubjects  = []string{"a", "b", "c"}
	lwSources   = []string{"observed", "relayed"}
	lwConfs     = []float64{0.1, 0.2, 0.2, 0.5, 0.9, 1}
	lwRuleConfs = []float64{0.15, 0.2, 0.5, 0.9, 1}
	lwMinConfs  = []float64{0, 0.2, 0.5, 0.9, 1}
	lwFloors    = []float64{0, 0.2, 0.5}
	lwDiscs     = []string{"", "x", "y"}
	lwTTLs      = []int64{0, 0, 1, 2, 5}
)

func lwPick[T any](r *rand.Rand, xs []T) T { return lawtest.Pick(r, xs) }

// lwSubject draws a fact subject; the empty subject appears now and then.
func lwSubject(r *rand.Rand) string {
	if r.Intn(8) == 0 {
		return ""
	}
	return lwPick(r, []string{"a", "b", "c", "d"})
}

type scenario struct {
	cfg   infer.Config
	rules []infer.Rule
	floor float64
}

// lwRule builds one valid random rule. With chain false, requirements use only
// the t-types and products only the p-types, so no rule feeds another.
func lwRule(r *rand.Rand, id string, chain, ttl bool) infer.Rule {
	reqTypes := lwObsTypes
	if chain {
		reqTypes = lwAllTypes
	}
	rule := infer.Rule{ID: id, Confidence: lwPick(r, lwRuleConfs)}
	allFixed := true
	for i, n := 0, 1+r.Intn(3); i < n; i++ {
		q := infer.Requirement{Type: lwPick(r, reqTypes)}
		if r.Intn(4) == 0 {
			q.Subject = lwPick(r, lwSubjects)
		} else {
			allFixed = false
		}
		if r.Intn(2) == 0 {
			v := lwPick(r, lwMinConfs)
			q.MinConfidence = &v
		}
		if r.Intn(4) == 0 {
			q.Sources = lwPick(r, [][]string{{"observed"}, {"relayed"}, {"derived"}, {"observed", "relayed"}})
		}
		rule.Requires = append(rule.Requires, q)
	}
	rule.Produces = infer.Product{Type: lwPick(r, lwProdTypes), Private: r.Intn(4) == 0, Payload: "payload-" + id}
	if chain && r.Intn(5) == 0 {
		rule.Produces.Type = lwPick(r, lwObsTypes)
	}
	if allFixed || r.Intn(5) == 0 {
		rule.Produces.Subject = lwPick(r, lwSubjects)
	}
	if ttl {
		rule.Produces.TTL = lwPick(r, lwTTLs)
	}
	return rule
}

func lwScenario(r *rand.Rand, chain, ttl bool, maxPasses int) scenario {
	cfg := infer.DefaultConfig()
	cfg.MaxPasses = maxPasses
	cfg.IDPrefix = lwPick(r, []string{"inferred", "inf"})
	cfg.DerivedKind = lwPick(r, []string{"derived", "deduced"})
	sc := scenario{cfg: cfg, floor: lwPick(r, lwFloors)}
	for i, n := 0, 1+r.Intn(4); i < n; i++ {
		sc.rules = append(sc.rules, lwRule(r, fmt.Sprintf("r%d", i), chain, ttl))
	}
	return sc
}

func lwFact(r *rand.Rand, now knowledge.Tick) knowledge.Fact {
	f := knowledge.Fact{
		Type:          lwPick(r, lwAllTypes),
		Subject:       lwSubject(r),
		Discriminator: lwPick(r, lwDiscs),
		Confidence:    lwPick(r, lwConfs),
		Source:        lwPick(r, lwSources),
		Observed:      now,
	}
	if r.Intn(3) == 0 {
		e := now + knowledge.Tick(r.Intn(6)-1) // now-1 .. now+4: includes expiry equal to now
		f.Expiry = &e
	}
	return f
}

func lwDesc(f knowledge.Fact) string {
	e := "none"
	if f.Expiry != nil {
		e = fmt.Sprint(*f.Expiry)
	}
	return fmt.Sprintf("%s/%q/%q %s c=%v exp=%s", f.Type, f.Subject, f.Discriminator, f.Source, f.Confidence, e)
}

func lwNewStore(floor float64) *knowledge.Store {
	kc := knowledge.DefaultConfig()
	kc.QueryFloor = floor
	st, err := knowledge.NewStore(kc)
	if err != nil {
		panic(err)
	}
	return st
}

// ---------------------------------------------------------------------------
// World: one engine, one store, one tick.

type world struct {
	sc      scenario
	eng     *infer.Engine
	st      *knowledge.Store
	now     knowledge.Tick
	last    infer.Result
	lastErr error
	runs    int
}

func lwNewWorld(sc scenario, opts ...infer.Option) *world {
	eng, err := infer.New(sc.cfg, sc.rules, opts...)
	if err != nil {
		panic(err)
	}
	return &world{sc: sc, eng: eng, st: lwNewStore(sc.floor)}
}

type lwOp func(w *world, r *rand.Rand) (string, error)

func lwOpAdd(w *world, r *rand.Rand) (string, error) {
	f := lwFact(r, w.now)
	_, err := w.st.Add(f)
	return "add " + lwDesc(f), err
}

func lwOpAdvance(w *world, r *rand.Rand) (string, error) {
	d := r.Intn(4)
	w.now += knowledge.Tick(d)
	return fmt.Sprintf("advance %d to tick %d", d, w.now), nil
}

func lwOpRun(w *world, r *rand.Rand) (string, error) {
	w.runs++
	w.last, w.lastErr = w.eng.Run(w.st, w.now)
	return fmt.Sprintf("run at tick %d", w.now), w.lastErr
}

func lwActions(ops map[string]int, fns map[string]lwOp) []lawtest.Action[*world] {
	var out []lawtest.Action[*world]
	for _, name := range slices.Sorted(mapKeys(ops)) {
		fn := fns[name]
		out = append(out, lawtest.Action[*world]{Name: name, Weight: ops[name], Run: func(w *world, r *rand.Rand) (string, error) { return fn(w, r) }})
	}
	return out
}

func mapKeys[K comparable, V any](m map[K]V) func(yield func(K) bool) {
	return func(yield func(K) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}

func (w *world) isDerived(f knowledge.Fact) bool {
	return f.Source == w.sc.cfg.DerivedKind && strings.HasPrefix(f.ID, w.sc.cfg.IDPrefix+":")
}

func (w *world) derivedFacts() []knowledge.Fact {
	var out []knowledge.Fact
	for _, f := range w.st.All() {
		if w.isDerived(f) {
			out = append(out, f)
		}
	}
	return out
}

// ruleOf finds the rule that owns a derived ID. Rule IDs and subjects in the
// generators never contain ':' so the split is unambiguous.
func (w *world) ruleOf(id string) (infer.Rule, bool) {
	for _, r := range w.sc.rules {
		if strings.HasPrefix(id, w.sc.cfg.IDPrefix+":"+r.ID+":") {
			return r, true
		}
	}
	return infer.Rule{}, false
}

// lwFixpoint runs until a Run derives nothing (bounded).
func lwFixpoint(w *world) error {
	for range 60 {
		if _, err := lwOpRun(w, nil); err != nil {
			return err
		}
		if len(w.last.Derived) == 0 {
			return nil
		}
	}
	return errors.New("no fixpoint within 60 runs")
}

// ---------------------------------------------------------------------------
// Oracle: an independent restatement of one inference pass (spec B3).

func lwMatch(f knowledge.Fact, q infer.Requirement, floor float64, now knowledge.Tick) bool {
	if f.Type != q.Type {
		return false
	}
	if q.Subject != "" && f.Subject != q.Subject {
		return false
	}
	if len(q.Sources) > 0 && !slices.Contains(q.Sources, f.Source) {
		return false
	}
	min := floor
	if q.MinConfidence != nil {
		min = *q.MinConfidence
	}
	if f.Confidence < min {
		return false
	}
	return f.Expiry == nil || *f.Expiry > now
}

// lwBest is the highest-confidence matching fact, lowest ID on ties.
func lwBest(all []knowledge.Fact, q infer.Requirement, floor float64, now knowledge.Tick, keep func(knowledge.Fact) bool) (knowledge.Fact, bool) {
	var best knowledge.Fact
	found := false
	for _, f := range all {
		if !lwMatch(f, q, floor, now) || (keep != nil && !keep(f)) {
			continue
		}
		if !found || f.Confidence > best.Confidence || (f.Confidence == best.Confidence && f.ID < best.ID) {
			best, found = f, true
		}
	}
	return best, found
}

// lwOracle returns the facts one pass over all would add, in the order the
// engine adds them, one per ID (an equal-confidence duplicate ID is a tie the
// store keeps the first of).
func lwOracle(all []knowledge.Fact, sc scenario, now knowledge.Tick) []knowledge.Fact {
	var subjects []string
	for _, f := range all {
		subjects = append(subjects, f.Subject)
	}
	slices.Sort(subjects)
	subjects = slices.Compact(subjects)

	var out []knowledge.Fact
	seen := map[string]bool{}
	for _, rule := range sc.rules {
		unbound := slices.ContainsFunc(rule.Requires, func(q infer.Requirement) bool { return q.Subject == "" })
		cands := subjects
		if !unbound {
			cands = []string{rule.Produces.Subject}
		}
		for _, s := range cands {
			var premises []string
			ok := true
			for _, q := range rule.Requires {
				var keep func(knowledge.Fact) bool
				if q.Subject == "" {
					keep = func(f knowledge.Fact) bool { return f.Subject == s }
				}
				p, found := lwBest(all, q, sc.floor, now, keep)
				if !found {
					ok = false
					break
				}
				premises = append(premises, p.ID)
			}
			if !ok {
				continue
			}
			slices.Sort(premises)
			premises = slices.Compact(premises)
			subject := s
			if rule.Produces.Subject != "" {
				subject = rule.Produces.Subject
			}
			id := sc.cfg.IDPrefix + ":" + rule.ID + ":" + subject
			if seen[id] {
				continue
			}
			seen[id] = true
			f := knowledge.Fact{
				ID: id, Type: rule.Produces.Type, Subject: subject, Payload: rule.Produces.Payload,
				Confidence: rule.Confidence, Source: sc.cfg.DerivedKind, Prov: knowledge.Provenance{Premises: premises},
				Observed: now, Private: rule.Produces.Private,
			}
			if rule.Produces.TTL > 0 {
				e := now + knowledge.Tick(rule.Produces.TTL)
				f.Expiry = &e
			}
			out = append(out, f)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// Twins: two worlds driven in lockstep.

type twins struct{ a, b *world }

// lwTwinAction applies op to both worlds with identical randomness.
func lwTwinAction(name string, weight int, op lwOp) lawtest.Action[*twins] {
	return lawtest.Action[*twins]{Name: name, Weight: weight, Run: func(s *twins, r *rand.Rand) (string, error) {
		seed := r.Int63()
		desc, ea := op(s.a, rand.New(rand.NewSource(seed)))
		_, eb := op(s.b, rand.New(rand.NewSource(seed)))
		if fmt.Sprint(ea) != fmt.Sprint(eb) {
			return desc, fmt.Errorf("errors differ: %v vs %v", ea, eb)
		}
		return desc, ea
	}}
}

func lwSameResult(x, y infer.Result, ordered bool) error {
	if x.Passes != y.Passes || x.Truncated != y.Truncated || len(x.Derived) != len(y.Derived) {
		return fmt.Errorf("results differ: %+v vs %+v", x, y)
	}
	if ordered {
		if !reflect.DeepEqual(x, y) {
			return fmt.Errorf("results differ: %+v vs %+v", x, y)
		}
		return nil
	}
	key := func(r infer.Result) []string {
		var ks []string
		for _, d := range r.Derived {
			ks = append(ks, fmt.Sprintf("%s/%v", d.ID, d.Outcome))
		}
		slices.Sort(ks)
		return ks
	}
	if !slices.Equal(key(x), key(y)) {
		return fmt.Errorf("derived sets differ: %v vs %v", key(x), key(y))
	}
	return nil
}

func lwSameState(ordered bool) func(*twins) error {
	return func(s *twins) error {
		if s.a.now != s.b.now {
			return fmt.Errorf("ticks differ: %d vs %d", s.a.now, s.b.now)
		}
		if err := lwSameResult(s.a.last, s.b.last, ordered); err != nil {
			return err
		}
		if !reflect.DeepEqual(s.a.st.All(), s.b.st.All()) {
			return fmt.Errorf("stores differ:\n a=%+v\n b=%+v", s.a.st.All(), s.b.st.All())
		}
		return nil
	}
}

func lwTwinOps() []lawtest.Action[*twins] {
	return []lawtest.Action[*twins]{
		lwTwinAction("add", 6, lwOpAdd),
		lwTwinAction("advance", 2, lwOpAdvance),
		lwTwinAction("run", 4, lwOpRun),
	}
}

// lwGuard fails the test if a law never reached the situation it is about.
func lwGuard(t *testing.T, what string, n *int) {
	t.Helper()
	if *n == 0 {
		t.Errorf("law is vacuous: %s never happened", what)
	}
}

// ---------------------------------------------------------------------------
// H21: every derived fact is sound.

func lwCheckSound(w *world, f knowledge.Fact, strict bool) error {
	rule, ok := w.ruleOf(f.ID)
	if !ok {
		return fmt.Errorf("%s: ID matches no rule", f.ID)
	}
	if f.Source != w.sc.cfg.DerivedKind {
		return fmt.Errorf("%s: source %q, want %q", f.ID, f.Source, w.sc.cfg.DerivedKind)
	}
	if f.Confidence != rule.Confidence {
		return fmt.Errorf("%s: confidence %v, want rule confidence %v", f.ID, f.Confidence, rule.Confidence)
	}
	if f.Type != rule.Produces.Type {
		return fmt.Errorf("%s: type %q, want %q", f.ID, f.Type, rule.Produces.Type)
	}
	if rule.Produces.Subject != "" && f.Subject != rule.Produces.Subject {
		return fmt.Errorf("%s: subject %q, want fixed %q", f.ID, f.Subject, rule.Produces.Subject)
	}
	if want := w.sc.cfg.IDPrefix + ":" + rule.ID + ":" + f.Subject; f.ID != want {
		return fmt.Errorf("ID %q, want %q", f.ID, want)
	}
	prem := f.Prov.Premises
	if len(prem) == 0 || len(prem) > len(rule.Requires) {
		return fmt.Errorf("%s: %d premises for %d requirements", f.ID, len(prem), len(rule.Requires))
	}
	if !slices.IsSorted(prem) || len(slices.Compact(slices.Clone(prem))) != len(prem) {
		return fmt.Errorf("%s: premises %q not sorted and unique", f.ID, prem)
	}
	var facts []knowledge.Fact
	for _, id := range prem {
		p, ok := w.st.Get(id)
		if !ok {
			return fmt.Errorf("%s: premise %q is not in the store", f.ID, id)
		}
		facts = append(facts, p)
	}
	if !strict {
		return nil
	}
	// Every requirement is met by a premise, and the unbound ones agree on one subject.
	bound := map[string]bool{}
	for _, p := range facts {
		bound[p.Subject] = true
	}
	for s := range bound {
		if rule.Produces.Subject == "" && s != f.Subject {
			continue
		}
		all := true
		for _, q := range rule.Requires {
			met := slices.ContainsFunc(facts, func(p knowledge.Fact) bool {
				return lwMatch(p, q, w.sc.floor, w.now) && (q.Subject != "" || p.Subject == s)
			})
			all = all && met
		}
		if all {
			return nil
		}
	}
	// A rule with only fixed requirements has no bound subject to agree on.
	all := true
	for _, q := range rule.Requires {
		all = all && q.Subject != "" && slices.ContainsFunc(facts, func(p knowledge.Fact) bool { return lwMatch(p, q, w.sc.floor, w.now) })
	}
	if all {
		return nil
	}
	return fmt.Errorf("%s: premises %q do not satisfy rule %s at tick %d", f.ID, prem, rule.ID, w.now)
}

func TestLaw_H21_DerivedFactsAreSound(t *testing.T) {
	for _, chain := range []bool{false, true} {
		t.Run(fmt.Sprintf("chain=%v", chain), func(t *testing.T) {
			derived := 0
			run := func(w *world, r *rand.Rand) (string, error) {
				desc, err := lwOpRun(w, r)
				if err != nil {
					return desc, err
				}
				for _, d := range w.last.Derived {
					f, ok := w.st.Get(d.ID)
					if !ok {
						return desc, fmt.Errorf("derived %s is not in the store", d.ID)
					}
					if err := lwCheckSound(w, f, true); err != nil {
						return desc, err
					}
					if f.Observed != w.now {
						return desc, fmt.Errorf("%s: observed %d, want %d", f.ID, f.Observed, w.now)
					}
					derived++
				}
				return desc, nil
			}
			lawtest.Run(t, lawtest.Law[*world]{
				Name: "H21",
				Setup: func(r *rand.Rand) *world {
					passes := 1
					if chain {
						passes = lwPick(r, []int{2, 3, 6})
					}
					return lwNewWorld(lwScenario(r, chain, true, passes))
				},
				Actions: lwActions(map[string]int{"add": 6, "advance": 2, "run": 4}, map[string]lwOp{"add": lwOpAdd, "advance": lwOpAdvance, "run": run}),
				Invariants: []func(*world) error{func(w *world) error {
					for _, f := range w.derivedFacts() {
						if err := lwCheckSound(w, f, false); err != nil {
							return err
						}
					}
					return nil
				}},
			}, lawtest.WithMinSteps(1500))
			lwGuard(t, "a derivation", &derived)
		})
	}
}

// ---------------------------------------------------------------------------
// H22: Run is idempotent.

func TestLaw_H22_RunIsIdempotent(t *testing.T) {
	cases := []struct {
		name   string
		chain  bool
		passes []int
	}{
		{"one pass, rules do not chain", false, []int{1}},
		{"several passes, chaining rules", true, []int{2, 3, 6}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			again, truncated := 0, 0
			runTwice := func(w *world, r *rand.Rand) (string, error) {
				desc, err := lwOpRun(w, r)
				if err != nil {
					return desc, err
				}
				if w.last.Truncated {
					truncated++
					// A truncated Run may leave chaining undone; repeated Runs must converge.
					if err := lwFixpoint(w); err != nil {
						return desc, err
					}
				}
				before := w.st.All()
				if _, err := lwOpRun(w, r); err != nil {
					return desc, err
				}
				if len(w.last.Derived) != 0 {
					return desc, fmt.Errorf("second Run at tick %d derived %d facts: %+v", w.now, len(w.last.Derived), w.last.Derived)
				}
				if !reflect.DeepEqual(before, w.st.All()) {
					return desc, errors.New("second Run changed the store")
				}
				again++
				return desc, nil
			}
			lawtest.Run(t, lawtest.Law[*world]{
				Name: "H22",
				Setup: func(r *rand.Rand) *world {
					return lwNewWorld(lwScenario(r, c.chain, true, lwPick(r, c.passes)))
				},
				Actions: lwActions(map[string]int{"add": 5, "advance": 2, "run-twice": 4, "run": 1},
					map[string]lwOp{"add": lwOpAdd, "advance": lwOpAdvance, "run-twice": runTwice, "run": lwOpRun}),
			}, lawtest.WithMinSteps(1500))
			lwGuard(t, "a repeated Run", &again)
			if c.chain {
				t.Logf("truncated runs seen: %d", truncated)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// H23: Run is monotone: adding facts never removes a derivation.

// lwVisible reports whether Find at the world's tick returns the fact.
func lwVisible(w *world, id string) bool {
	f, ok := w.st.Get(id)
	if !ok {
		return false
	}
	for _, g := range w.st.Find(knowledge.Query{Type: f.Type, Subject: f.Subject}, w.now) {
		if g.ID == id {
			return true
		}
	}
	return false
}

func lwMono(t *testing.T, ttl bool) {
	derived := 0
	check := func(s *twins, r *rand.Rand) (string, error) {
		for _, w := range []*world{s.a, s.b} {
			if err := lwFixpoint(w); err != nil {
				return "fixpoint", err
			}
		}
		for _, f := range s.a.derivedFacts() {
			derived++
			g, ok := s.b.st.Get(f.ID)
			if !ok {
				return "check", fmt.Errorf("derivation %s lost after adding facts", f.ID)
			}
			if g.Confidence < f.Confidence {
				return "check", fmt.Errorf("derivation %s weakened from %v to %v", f.ID, f.Confidence, g.Confidence)
			}
			if ttl && lwVisible(s.a, f.ID) && !lwVisible(s.b, f.ID) {
				return "check", fmt.Errorf("derivation %s visible without the extra facts but not with them", f.ID)
			}
		}
		return "check both to fixpoint", nil
	}
	extra := 0
	lawtest.Run(t, lawtest.Law[*twins]{
		Name: "H23",
		Setup: func(r *rand.Rand) *twins {
			sc := lwScenario(r, true, ttl, lwPick(r, []int{2, 6}))
			return &twins{a: lwNewWorld(sc), b: lwNewWorld(sc)}
		},
		Actions: []lawtest.Action[*twins]{
			lwTwinAction("add-both", 5, lwOpAdd),
			{Name: "add-only-b", Weight: 4, Run: func(s *twins, r *rand.Rand) (string, error) {
				// Precondition: extra facts get fresh IDs. A same-ID fact from a
				// higher-ranked source may replace a stronger one, which is the
				// store's merge rule and not an inference concern.
				f := lwFact(r, s.b.now)
				extra++
				f.Discriminator = fmt.Sprintf("extra-%d", extra)
				_, err := s.b.st.Add(f)
				return "add only to b " + lwDesc(f), err
			}},
			lwTwinAction("advance", 2, lwOpAdvance),
			{Name: "run-both", Weight: 4, Run: check},
		},
	}, lawtest.WithMinSteps(1500))
	lwGuard(t, "a derivation", &derived)
}

func TestLaw_H23_RunIsMonotone(t *testing.T) {
	t.Run("rules without ttl", func(t *testing.T) { lwMono(t, false) })
	t.Run("rules with ttl", func(t *testing.T) {
		lwMono(t, true)
	})
}

// ---------------------------------------------------------------------------
// H24: inference never changes a non-derived fact; a derived fact never
// outranks an observed one.

func TestLaw_H24_NonDerivedFactsAreUntouched(t *testing.T) {
	collided, derived := 0, 0
	collide := func(w *world, r *rand.Rand) (string, error) {
		rule := lwPick(r, w.sc.rules)
		subject := rule.Produces.Subject
		if subject == "" {
			subject = lwPick(r, lwSubjects)
		}
		f := knowledge.Fact{
			ID: w.sc.cfg.IDPrefix + ":" + rule.ID + ":" + subject, Type: rule.Produces.Type, Subject: subject,
			Confidence: lwPick(r, lwConfs), Source: lwPick(r, lwSources), Observed: w.now,
		}
		_, err := w.st.Add(f)
		collided++
		return "add colliding " + lwDesc(f) + " id=" + f.ID, err
	}
	run := func(w *world, r *rand.Rand) (string, error) {
		var before []knowledge.Fact
		for _, f := range w.st.All() {
			if f.Source != w.sc.cfg.DerivedKind {
				before = append(before, f)
			}
		}
		desc, err := lwOpRun(w, r)
		if err != nil {
			return desc, err
		}
		for _, f := range before {
			g, ok := w.st.Get(f.ID)
			if !ok || !reflect.DeepEqual(f, g) {
				return desc, fmt.Errorf("non-derived fact changed by Run: %+v -> %+v (present %v)", f, g, ok)
			}
		}
		derived += len(w.last.Derived)
		return desc, nil
	}
	lawtest.Run(t, lawtest.Law[*world]{
		Name: "H24",
		Setup: func(r *rand.Rand) *world {
			return lwNewWorld(lwScenario(r, true, true, lwPick(r, []int{1, 2, 3})))
		},
		Actions: lwActions(map[string]int{"add": 5, "advance": 2, "collide": 3, "run": 4},
			map[string]lwOp{"add": lwOpAdd, "advance": lwOpAdvance, "collide": collide, "run": run}),
	}, lawtest.WithMinSteps(1500))
	lwGuard(t, "a collision", &collided)
	lwGuard(t, "a derivation", &derived)
}

func TestLaw_H24_CollisionWithAnotherTypeIsReportedNotOverwritten(t *testing.T) {
	rules := []infer.Rule{simple("r", "a", "b", 0.9), simple("other", "a", "c", 0.9)}
	e := engine(t, infer.DefaultConfig(), rules...)
	s := store(t)
	clash := knowledge.Fact{ID: "inferred:r:x", Type: "unrelated", Subject: "x", Confidence: 0.3, Source: "observed"}
	if _, err := s.Add(clash); err != nil {
		t.Fatal(err)
	}
	put(t, s, "a", "x", 0.9)
	res, err := e.Run(s, 0)
	if !errors.Is(err, knowledge.ErrIdentityMismatch) {
		t.Fatalf("err = %v, want ErrIdentityMismatch", err)
	}
	if got, _ := s.Get(clash.ID); got.Type != "unrelated" || got.Confidence != 0.3 || got.Source != "observed" {
		t.Errorf("colliding fact was changed: %+v", got)
	}
	if !slices.Equal(ids(res), []string{"inferred:other:x"}) {
		t.Errorf("derived %v, want only the rule that did not collide", ids(res))
	}
}

// ---------------------------------------------------------------------------
// H25: permuting the rule list does not change the final store.

func TestLaw_H25_RuleOrderDoesNotMatter(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*twins]{
		Name: "H25",
		Setup: func(r *rand.Rand) *twins {
			sc := lwScenario(r, true, true, lwPick(r, []int{1, 2, 3, 6}))
			sc2 := sc
			sc2.rules = slices.Clone(sc.rules)
			r.Shuffle(len(sc2.rules), func(i, j int) { sc2.rules[i], sc2.rules[j] = sc2.rules[j], sc2.rules[i] })
			slices.Reverse(sc2.rules) // make a non-identity order likely for small lists
			return &twins{a: lwNewWorld(sc), b: lwNewWorld(sc2)}
		},
		Actions:    lwTwinOps(),
		Invariants: []func(*twins) error{lwSameState(false)},
	}, lawtest.WithMinSteps(1500))
}

// ---------------------------------------------------------------------------
// H26: a chain of n dependent rules needs n passes.

func TestLaw_H26_ChainNeedsNPasses(t *testing.T) {
	subjects := []string{"x", "y"}
	for n := 1; n <= 8; n++ {
		for m := 1; m <= n+3; m++ {
			t.Run(fmt.Sprintf("rules=%d/max_passes=%d", n, m), func(t *testing.T) {
				var rules []infer.Rule
				for i := range n {
					rules = append(rules, simple(fmt.Sprintf("c%d", i), fmt.Sprintf("k%d", i), fmt.Sprintf("k%d", i+1), 0.9))
				}
				rand.New(rand.NewSource(int64(n*100+m))).Shuffle(n, func(i, j int) { rules[i], rules[j] = rules[j], rules[i] })
				cfg := infer.DefaultConfig()
				cfg.MaxPasses = m
				e := engine(t, cfg, rules...)
				s := store(t)
				for _, sub := range subjects {
					put(t, s, "k0", sub, 0.9)
				}
				depth := 0
				for runNo := 1; ; runNo++ {
					res := run(t, e, s, 0)
					levels := min(depth+m, n) - depth
					var want []string
					for lv := depth + 1; lv <= depth+levels; lv++ {
						for _, sub := range subjects {
							want = append(want, fmt.Sprintf("inferred:c%d:%s", lv-1, sub))
						}
					}
					if !slices.Equal(ids(res), want) {
						t.Fatalf("run %d derived %v, want %v", runNo, ids(res), want)
					}
					wantPasses := 1
					if levels > 0 {
						wantPasses = min(levels+1, m)
					}
					if res.Passes != wantPasses {
						t.Errorf("run %d: Passes = %d, want %d", runNo, res.Passes, wantPasses)
					}
					if wantTrunc := m > 1 && levels == m; res.Truncated != wantTrunc {
						t.Errorf("run %d: Truncated = %v, want %v", runNo, res.Truncated, wantTrunc)
					}
					if levels == 0 {
						break
					}
					depth += levels
					if runNo > n+2 {
						t.Fatal("no convergence")
					}
				}
				if depth != n {
					t.Errorf("chain reached depth %d, want %d", depth, n)
				}
			})
		}
	}
}

// ---------------------------------------------------------------------------
// H35: determinism. H36: hooks, logger and clock never change outcomes.

func TestLaw_H35_Deterministic(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*twins]{
		Name: "H35",
		Setup: func(r *rand.Rand) *twins {
			sc := lwScenario(r, true, true, lwPick(r, []int{1, 2, 3, 6}))
			return &twins{a: lwNewWorld(sc), b: lwNewWorld(sc)}
		},
		Actions: append(lwTwinOps(), lawtest.Action[*twins]{Name: "rebuild-b", Weight: 1, Run: func(s *twins, r *rand.Rand) (string, error) {
			// An Engine keeps no state between Runs: a fresh one behaves the same.
			eng, err := infer.New(s.b.sc.cfg, s.b.sc.rules)
			s.b.eng = eng
			return "rebuild engine b", err
		}}),
		Invariants: []func(*twins) error{lwSameState(true)},
	}, lawtest.WithMinSteps(1500))
}

func TestLaw_H36_ObservationNeverChangesOutcomes(t *testing.T) {
	type rig struct {
		twins
		onRun, onDone, minDur int
		hookRes               []infer.Result
		hookErrs              []error
		ticks                 int
	}
	runs := 0
	lawtest.Run(t, lawtest.Law[*rig]{
		Name: "H36",
		Setup: func(r *rand.Rand) *rig {
			sc := lwScenario(r, true, true, lwPick(r, []int{1, 2, 3, 6}))
			g := &rig{}
			// A clock that sometimes steps backwards: durations must floor at 0.
			steps := []time.Duration{0, 5, -3, 10, 1, -20, 7}
			base := time.Unix(1000, 0)
			clock := func() time.Time {
				g.ticks++
				base = base.Add(steps[g.ticks%len(steps)])
				return base
			}
			logger := slog.New(slog.NewTextHandler(&strings.Builder{}, &slog.HandlerOptions{Level: slog.LevelDebug}))
			g.a = lwNewWorld(sc)
			g.b = lwNewWorld(sc,
				infer.WithLogger(logger), infer.WithClock(clock),
				infer.WithHooks(infer.Hooks{OnRun: func(res infer.Result, err error) {
					g.onRun++
					g.hookRes = append(g.hookRes, res)
					g.hookErrs = append(g.hookErrs, err)
				}}),
				infer.WithHooks(infer.Hooks{OnRunDone: func(d time.Duration) {
					g.onDone++
					if d < 0 {
						g.minDur = -1
					}
				}}),
			)
			return g
		},
		Actions: []lawtest.Action[*rig]{
			{Name: "add", Weight: 6, Run: func(s *rig, r *rand.Rand) (string, error) {
				return lwTwinAction("add", 1, lwOpAdd).Run(&s.twins, r)
			}},
			{Name: "advance", Weight: 2, Run: func(s *rig, r *rand.Rand) (string, error) {
				return lwTwinAction("advance", 1, lwOpAdvance).Run(&s.twins, r)
			}},
			{Name: "run", Weight: 4, Run: func(s *rig, r *rand.Rand) (string, error) {
				runs++
				return lwTwinAction("run", 1, lwOpRun).Run(&s.twins, r)
			}},
		},
		Invariants: []func(*rig) error{
			func(s *rig) error { return lwSameState(true)(&s.twins) },
			func(s *rig) error {
				if s.onRun != s.b.runs || s.onDone != s.b.runs {
					return fmt.Errorf("hooks fired %d/%d times for %d runs", s.onRun, s.onDone, s.b.runs)
				}
				if s.minDur < 0 {
					return errors.New("OnRunDone saw a negative duration")
				}
				if n := len(s.hookRes); n > 0 && (!reflect.DeepEqual(s.hookRes[n-1], s.b.last) || s.hookErrs[n-1] != s.b.lastErr) {
					return errors.New("OnRun saw a result other than the one Run returned")
				}
				return nil
			},
		},
	}, lawtest.WithMinSteps(1500))
	lwGuard(t, "a Run", &runs)
}

func TestLaw_H36_OnRunFiresBeforeOnRunDone(t *testing.T) {
	var order []string
	now := time.Unix(0, 0)
	e, err := infer.New(infer.DefaultConfig(), []infer.Rule{simple("r", "a", "b", 0.5)},
		infer.WithClock(func() time.Time { return now }),
		infer.WithHooks(infer.Hooks{OnRun: func(infer.Result, error) { order = append(order, "OnRun") }}),
		infer.WithHooks(infer.Hooks{OnRunDone: func(time.Duration) { order = append(order, "OnRunDone") }}))
	if err != nil {
		t.Fatal(err)
	}
	run(t, e, store(t), 0)
	if want := []string{"OnRun", "OnRunDone"}; !slices.Equal(order, want) {
		t.Errorf("hook order %v, want %v", order, want)
	}
}

// ---------------------------------------------------------------------------
// X1: while the premises hold, the conclusion is found at every tick.

func TestLaw_X1_ConclusionSurvivesItsOwnExpiry(t *testing.T) {
	checked := 0
	run := func(w *world, r *rand.Rand) (string, error) {
		want := lwOracle(w.st.All(), w.sc, w.now)
		desc, err := lwOpRun(w, r)
		if err != nil {
			return desc, err
		}
		for _, e := range want {
			if e.Confidence < w.sc.floor {
				continue // derived below the query floor: stored but never found
			}
			found := false
			for _, f := range w.st.Find(knowledge.Query{Type: e.Type, Subject: e.Subject}, w.now) {
				found = found || f.ID == e.ID
			}
			if !found {
				got, _ := w.st.Get(e.ID)
				return desc, fmt.Errorf("premises hold at tick %d but %s is not found (stored copy: %+v)", w.now, e.ID, got)
			}
			checked++
		}
		return desc, nil
	}
	premise := func(w *world, r *rand.Rand) (string, error) {
		f := lwFact(r, w.now)
		f.Type, f.Expiry, f.Confidence = lwPick(r, lwObsTypes), nil, lwPick(r, []float64{0.5, 0.9, 1})
		_, err := w.st.Add(f)
		return "add lasting premise " + lwDesc(f), err
	}
	lawtest.Run(t, lawtest.Law[*world]{
		Name:  "X1",
		Setup: func(r *rand.Rand) *world { return lwNewWorld(lwScenario(r, false, true, 1)) },
		Actions: lwActions(map[string]int{"premise": 4, "add": 2, "advance": 3, "run": 6},
			map[string]lwOp{"premise": premise, "add": lwOpAdd, "advance": lwOpAdvance, "run": run}),
	}, lawtest.WithMinSteps(1500))
	lwGuard(t, "a checked conclusion", &checked)
}

func TestRegression_ExpiredDerivedFactIsRederived(t *testing.T) {
	r := simple("r", "a", "b", 0.9)
	r.Produces.TTL = 2
	e := engine(t, infer.DefaultConfig(), r)
	s := store(t)
	put(t, s, "a", "x", 0.9)
	for tick := knowledge.Tick(0); tick <= 6; tick++ {
		run(t, e, s, tick)
		if got := s.Find(knowledge.Query{Type: "b"}, tick); len(got) != 1 {
			t.Fatalf("tick %d: %d conclusions found, want 1 while the premise holds", tick, len(got))
		}
	}
}

// ---------------------------------------------------------------------------
// L28: New validation, error aggregation and copying.

func lwValidRules() []infer.Rule {
	half := 0.5
	return []infer.Rule{
		{ID: "r0", Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "b"}, Confidence: 0.5},
		{ID: "r1", Requires: []infer.Requirement{{Type: "a", Subject: "s", MinConfidence: &half, Sources: []string{"observed"}}}, Produces: infer.Product{Type: "b", Subject: "s", TTL: 3, Payload: "p"}, Confidence: 1},
		{ID: "r2", Requires: []infer.Requirement{{Type: "a"}, {Type: "c", Subject: "s"}}, Produces: infer.Product{Type: "d"}, Confidence: 0.25},
	}
}

func TestLaw_L28_NewRejectsEachProblem(t *testing.T) {
	nan, inf := math.NaN(), math.Inf(1)
	num := func(v float64) *float64 { return &v }
	mutations := []struct {
		name   string
		mutate func(r *infer.Rule)
	}{
		{"empty id", func(r *infer.Rule) { r.ID = "" }},
		{"duplicate id", func(r *infer.Rule) { r.ID = "r0" }},
		{"no requirements", func(r *infer.Rule) { r.Requires = nil }},
		{"empty requirement list", func(r *infer.Rule) { r.Requires = []infer.Requirement{} }},
		{"requirement without type", func(r *infer.Rule) { r.Requires[0].Type = "" }},
		{"product without type", func(r *infer.Rule) { r.Produces.Type = "" }},
		{"min_confidence below 0", func(r *infer.Rule) { r.Requires[0].MinConfidence = num(-0.001) }},
		{"min_confidence above 1", func(r *infer.Rule) { r.Requires[0].MinConfidence = num(1.001) }},
		{"min_confidence NaN", func(r *infer.Rule) { r.Requires[0].MinConfidence = num(nan) }},
		{"min_confidence +Inf", func(r *infer.Rule) { r.Requires[0].MinConfidence = num(inf) }},
		{"confidence 0", func(r *infer.Rule) { r.Confidence = 0 }},
		{"confidence negative", func(r *infer.Rule) { r.Confidence = -0.1 }},
		{"confidence above 1", func(r *infer.Rule) { r.Confidence = 1.0001 }},
		{"confidence NaN", func(r *infer.Rule) { r.Confidence = nan }},
		{"negative ttl", func(r *infer.Rule) { r.Produces.TTL = -1 }},
		{"all fixed, no product subject", func(r *infer.Rule) {
			r.Requires = []infer.Requirement{{Type: "a", Subject: "s"}, {Type: "c", Subject: "t"}}
			r.Produces.Subject = ""
		}},
	}
	for _, m := range mutations {
		t.Run(m.name, func(t *testing.T) {
			rules := lwValidRules()
			rules[2] = infer.Rule{ID: "r2", Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "d"}, Confidence: 0.25}
			m.mutate(&rules[2])
			e, err := infer.New(infer.DefaultConfig(), rules)
			if e != nil || !errors.Is(err, infer.ErrInvalidRule) {
				t.Fatalf("New = %v, %v; want nil engine and ErrInvalidRule", e, err)
			}
			if errors.Is(err, infer.ErrInvalidConfig) {
				t.Errorf("rule problem also reported as a config problem: %v", err)
			}
			if !strings.Contains(err.Error(), "rule 2") {
				t.Errorf("error does not name rule 2: %v", err)
			}
		})
	}

	t.Run("boundaries are accepted", func(t *testing.T) {
		valid := []infer.Rule{
			{ID: "min-zero", Requires: []infer.Requirement{{Type: "a", MinConfidence: num(0)}}, Produces: infer.Product{Type: "b"}, Confidence: 1},
			{ID: "min-one", Requires: []infer.Requirement{{Type: "a", MinConfidence: num(1)}}, Produces: infer.Product{Type: "b"}, Confidence: math.SmallestNonzeroFloat64},
			{ID: "big-ttl", Requires: []infer.Requirement{{Type: "a", Subject: "s"}}, Produces: infer.Product{Type: "b", Subject: "s", TTL: math.MaxInt64}, Confidence: 0.5},
			{ID: "mixed", Requires: []infer.Requirement{{Type: "a", Subject: "s"}, {Type: "c"}}, Produces: infer.Product{Type: "b"}, Confidence: 0.5},
		}
		if _, err := infer.New(infer.DefaultConfig(), valid); err != nil {
			t.Errorf("New rejected valid boundary rules: %v", err)
		}
		if _, err := infer.New(infer.DefaultConfig(), nil); err != nil {
			t.Errorf("New rejected an empty rule list: %v", err)
		}
	})

	t.Run("all problems are reported together", func(t *testing.T) {
		for seed := int64(0); seed < 200; seed++ {
			r := rand.New(rand.NewSource(seed))
			n := 3 + r.Intn(5)
			var rules []infer.Rule
			for i := range n {
				rules = append(rules, infer.Rule{ID: fmt.Sprintf("r%d", i), Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "b"}, Confidence: 0.5})
			}
			// Each mutation yields exactly one problem. Rule 0 stays valid so
			// "duplicate id" always has an original to duplicate.
			broken := map[int]bool{}
			for i := 1; i < n; i++ {
				if r.Intn(2) == 0 {
					continue
				}
				broken[i] = true
				switch m := r.Intn(6); m {
				case 0:
					rules[i].ID = ""
				case 1:
					rules[i].ID = "r0"
				case 2:
					rules[i].Requires = nil
				case 3:
					rules[i].Confidence = 2
				case 4:
					rules[i].Produces.TTL = -5
				default:
					rules[i].Requires[0].MinConfidence = num(-1)
				}
			}
			cfg := infer.DefaultConfig()
			cfgProblems := 0
			if r.Intn(2) == 0 {
				cfg.MaxPasses, cfg.IDPrefix = 0, ""
				cfgProblems = 2
			}
			_, err := infer.New(cfg, rules)
			if len(broken) == 0 && cfgProblems == 0 {
				if err != nil {
					t.Fatalf("seed %d: valid input rejected: %v", seed, err)
				}
				continue
			}
			if err == nil {
				t.Fatalf("seed %d: invalid input accepted", seed)
			}
			if lines := strings.Count(err.Error(), "\n") + 1; lines != len(broken)+cfgProblems {
				t.Fatalf("seed %d: %d problems reported, want %d:\n%v", seed, lines, len(broken)+cfgProblems, err)
			}
			for i := range broken {
				if !strings.Contains(err.Error(), fmt.Sprintf("rule %d ", i)) {
					t.Fatalf("seed %d: rule %d is not named:\n%v", seed, i, err)
				}
			}
			if errors.Is(err, infer.ErrInvalidRule) != (len(broken) > 0) || errors.Is(err, infer.ErrInvalidConfig) != (cfgProblems > 0) {
				t.Fatalf("seed %d: wrong sentinels in %v", seed, err)
			}
		}
	})

	t.Run("one rule with several problems reports each", func(t *testing.T) {
		rules := []infer.Rule{{ID: "", Requires: nil, Produces: infer.Product{Type: "", TTL: -1}, Confidence: 0}}
		_, err := infer.New(infer.DefaultConfig(), rules)
		if n := strings.Count(err.Error(), "\n") + 1; n != 5 {
			t.Errorf("%d problems reported, want 5 (id, requirements, product type, confidence, ttl):\n%v", n, err)
		}
	})
}

func TestLaw_L28_NewCopiesTheRules(t *testing.T) {
	build := func() []infer.Rule {
		lo, hi := 0.2, 0.9
		return []infer.Rule{
			{ID: "r0", Requires: []infer.Requirement{{Type: "a", MinConfidence: &lo, Sources: []string{"observed"}}, {Type: "c"}}, Produces: infer.Product{Type: "b", TTL: 4}, Confidence: 0.6},
			{ID: "r1", Requires: []infer.Requirement{{Type: "a", MinConfidence: &hi, Sources: []string{"observed", "relayed"}}}, Produces: infer.Product{Type: "d"}, Confidence: 0.7},
		}
	}
	populate := func(t *testing.T) *knowledge.Store {
		s := store(t)
		put(t, s, "a", "x", 0.5)
		put(t, s, "c", "x", 0.5)
		if _, err := s.Add(knowledge.Fact{Type: "a", Subject: "y", Confidence: 0.95, Source: "relayed"}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	mutable := build()
	e, err := infer.New(infer.DefaultConfig(), mutable)
	if err != nil {
		t.Fatal(err)
	}
	ref := engine(t, infer.DefaultConfig(), build()...)

	// Scribble over every field the caller still holds.
	for i := range mutable {
		for j := range mutable[i].Requires {
			q := &mutable[i].Requires[j]
			q.Type, q.Subject = "zz", "zz"
			if q.MinConfidence != nil {
				*q.MinConfidence = 1
			}
			for k := range q.Sources {
				q.Sources[k] = "zz"
			}
		}
		mutable[i].Requires = nil
		mutable[i].ID, mutable[i].Confidence = "zz", 0.01
		mutable[i].Produces.Type, mutable[i].Produces.TTL = "zz", 99
	}
	mutable[0], mutable[1] = mutable[1], mutable[0]

	got, want := populate(t), populate(t)
	gr, wr := run(t, e, got, 10), run(t, ref, want, 10)
	if !reflect.DeepEqual(gr, wr) || !reflect.DeepEqual(got.All(), want.All()) {
		t.Errorf("engine changed after its input was mutated:\n got %+v\nwant %+v", got.All(), want.All())
	}
	if len(gr.Derived) == 0 {
		t.Error("vacuous: nothing derived")
	}
}

// ---------------------------------------------------------------------------
// L29: binding and subjects.

func TestLaw_L29_BindingAgreesWithTheOracle(t *testing.T) {
	compared := 0
	compare := func(w *world, r *rand.Rand) (string, error) {
		// A fresh store holding only the caller's facts, one pass.
		fresh := lwNewStore(w.sc.floor)
		for _, f := range w.st.All() {
			if _, err := fresh.Add(f); err != nil {
				return "clone", err
			}
		}
		want := lwOracle(fresh.All(), w.sc, w.now)
		res, err := w.eng.Run(fresh, w.now)
		desc := fmt.Sprintf("compare one pass at tick %d (%d facts)", w.now, fresh.Len()-len(res.Derived))
		if err != nil {
			return desc, err
		}
		var wantIDs []string
		for _, f := range want {
			wantIDs = append(wantIDs, f.ID)
		}
		if !slices.Equal(ids(res), wantIDs) {
			return desc, fmt.Errorf("derived %q, want %q", ids(res), wantIDs)
		}
		for _, f := range want {
			got, ok := fresh.Get(f.ID)
			if !ok || !reflect.DeepEqual(got, f) {
				return desc, fmt.Errorf("stored %+v, want %+v", got, f)
			}
			compared++
		}
		return desc, nil
	}
	lawtest.Run(t, lawtest.Law[*world]{
		Name: "L29",
		Setup: func(r *rand.Rand) *world {
			return lwNewWorld(lwScenario(r, false, true, 1))
		},
		Actions: lwActions(map[string]int{"add": 6, "advance": 2, "compare": 4},
			map[string]lwOp{"add": lwOpAdd, "advance": lwOpAdvance, "compare": compare}),
	}, lawtest.WithMinSteps(1500))
	lwGuard(t, "a compared derivation", &compared)
}

func TestLaw_L29_SubjectBindingExamples(t *testing.T) {
	half := 0.5
	cases := []struct {
		name  string
		rule  infer.Rule
		facts []knowledge.Fact
		want  []string // derived IDs in order
	}{
		{
			"unbound requirements share one subject",
			infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a"}, {Type: "b"}}, Produces: infer.Product{Type: "z"}, Confidence: 0.5},
			[]knowledge.Fact{fx("a", "x", 0.9), fx("b", "y", 0.9), fx("a", "y", 0.9), fx("b", "z", 0.9)},
			[]string{"inferred:r:y"},
		},
		{
			"fires once per subject present in every list, ascending",
			infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a"}, {Type: "b"}}, Produces: infer.Product{Type: "z"}, Confidence: 0.5},
			[]knowledge.Fact{fx("a", "s3", 0.9), fx("a", "s1", 0.9), fx("a", "s2", 0.9), fx("b", "s2", 0.9), fx("b", "s3", 0.9), fx("b", "s3", 0.5), fx("b", "s0", 0.9)},
			[]string{"inferred:r:s2", "inferred:r:s3"},
		},
		{
			"a fixed-subject requirement is checked independently of the bound subject",
			infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a"}, {Type: "b", Subject: "world"}}, Produces: infer.Product{Type: "z"}, Confidence: 0.5},
			[]knowledge.Fact{fx("a", "p", 0.9), fx("a", "q", 0.9), fx("b", "world", 0.9)},
			[]string{"inferred:r:p", "inferred:r:q"},
		},
		{
			"a missing fixed-subject requirement blocks every subject",
			infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a"}, {Type: "b", Subject: "world"}}, Produces: infer.Product{Type: "z"}, Confidence: 0.5},
			[]knowledge.Fact{fx("a", "p", 0.9), fx("b", "elsewhere", 0.9)},
			nil,
		},
		{
			"a fixed product subject overrides the bound one and the ID collapses",
			infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "z", Subject: "fixed"}, Confidence: 0.5},
			[]knowledge.Fact{fx("a", "p", 0.9), fx("a", "q", 0.9)},
			[]string{"inferred:r:fixed"},
		},
		{
			"only fixed requirements produce on the fixed product subject",
			infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a", Subject: "u"}, {Type: "b", Subject: "v", MinConfidence: &half}}, Produces: infer.Product{Type: "z", Subject: "w"}, Confidence: 0.5},
			[]knowledge.Fact{fx("a", "u", 0.9), fx("b", "v", 0.5)},
			[]string{"inferred:r:w"},
		},
		{
			"the empty subject binds like any other",
			infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a"}, {Type: "b"}}, Produces: infer.Product{Type: "z"}, Confidence: 0.5},
			[]knowledge.Fact{fx("a", "", 0.9), fx("b", "", 0.9), fx("a", "m", 0.9)},
			[]string{"inferred:r:"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := engine(t, infer.DefaultConfig(), c.rule)
			s := store(t)
			for _, f := range c.facts {
				if _, err := s.Add(f); err != nil {
					t.Fatal(err)
				}
			}
			res := run(t, e, s, 0)
			if !slices.Equal(ids(res), c.want) {
				t.Errorf("derived %q, want %q", ids(res), c.want)
			}
		})
	}
}

// Candidate subjects ascend by subject, not by the ID order the store returns
// facts in (caller-chosen IDs can disagree with subject order).
func TestLaw_L29_CandidatesAscendBySubjectNotByFactID(t *testing.T) {
	rule := infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a"}, {Type: "b"}}, Produces: infer.Product{Type: "z"}, Confidence: 0.5}
	e := engine(t, infer.DefaultConfig(), rule)
	s := store(t)
	for i, sub := range []string{"m", "k", "z", "b", "q"} { // IDs a-0..a-4 ascend while subjects do not
		for _, typ := range []string{"a", "b"} {
			if _, err := s.Add(knowledge.Fact{ID: fmt.Sprintf("%s-%d", typ, i), Type: typ, Subject: sub, Confidence: 0.9, Source: "observed"}); err != nil {
				t.Fatal(err)
			}
		}
	}
	want := []string{"inferred:r:b", "inferred:r:k", "inferred:r:m", "inferred:r:q", "inferred:r:z"}
	if got := ids(run(t, e, s, 0)); !slices.Equal(got, want) {
		t.Errorf("derived %q, want %q", got, want)
	}
}

// fx is a shorthand observed fact; distinct confidences keep IDs distinct through the discriminator.
func fx(typ, subject string, c float64) knowledge.Fact {
	return knowledge.Fact{Type: typ, Subject: subject, Discriminator: fmt.Sprint(c), Confidence: c, Source: "observed"}
}

// ---------------------------------------------------------------------------
// L30: premise IDs sorted and deduplicated; strongest-premise ties keep the lowest ID.

func TestLaw_L30_PremisesSortedDedupedAndTieBroken(t *testing.T) {
	t.Run("ties keep the lowest ID regardless of insertion order", func(t *testing.T) {
		for seed := int64(0); seed < 200; seed++ {
			r := rand.New(rand.NewSource(seed))
			n := 2 + r.Intn(5)
			var facts []knowledge.Fact
			for i := range n {
				c := lwPick(r, []float64{0.5, 0.5, 0.9, 0.9})
				facts = append(facts, knowledge.Fact{ID: fmt.Sprintf("f-%d", i), Type: "a", Subject: "x", Confidence: c, Source: "observed"})
			}
			r.Shuffle(n, func(i, j int) { facts[i], facts[j] = facts[j], facts[i] })
			top, lowest := 0.0, ""
			for _, f := range facts {
				if f.Confidence > top || (f.Confidence == top && f.ID < lowest) {
					top, lowest = f.Confidence, f.ID
				}
			}
			e := engine(t, infer.DefaultConfig(), simple("r", "a", "b", 0.5))
			s := store(t)
			for _, f := range facts {
				if _, err := s.Add(f); err != nil {
					t.Fatal(err)
				}
			}
			run(t, e, s, 0)
			got, _ := s.Get("inferred:r:x")
			if !slices.Equal(got.Prov.Premises, []string{lowest}) {
				t.Fatalf("seed %d: premises %v, want [%s] among %+v", seed, got.Prov.Premises, lowest, facts)
			}
		}
	})

	t.Run("premises are sorted by ID, not by requirement order, and deduplicated", func(t *testing.T) {
		rule := infer.Rule{ID: "r", Confidence: 0.5, Produces: infer.Product{Type: "z"}, Requires: []infer.Requirement{
			{Type: "t1"}, {Type: "t0"}, {Type: "t1"}, {Type: "t2", Subject: "fix"}, {Type: "t1", MinConfidence: ptr(0.0)},
		}}
		e := engine(t, infer.DefaultConfig(), rule)
		s := store(t)
		for _, f := range []knowledge.Fact{
			{ID: "m", Type: "t1", Subject: "x", Confidence: 0.9, Source: "observed"},
			{ID: "z", Type: "t0", Subject: "x", Confidence: 0.9, Source: "observed"},
			{ID: "a", Type: "t2", Subject: "fix", Confidence: 0.9, Source: "observed"},
			{ID: "weak", Type: "t1", Subject: "x", Confidence: 0.3, Source: "observed"},
		} {
			if _, err := s.Add(f); err != nil {
				t.Fatal(err)
			}
		}
		run(t, e, s, 0)
		got, _ := s.Get("inferred:r:x")
		if want := []string{"a", "m", "z"}; !slices.Equal(got.Prov.Premises, want) {
			t.Errorf("premises %v, want %v (three requirements share fact m)", got.Prov.Premises, want)
		}
	})

	t.Run("each candidate subject gets its own premise list", func(t *testing.T) {
		// Three fixed requirements leave spare capacity in the shared premise slice;
		// a candidate that appended into it in place would overwrite the previous one.
		rule := infer.Rule{ID: "r", Confidence: 0.5, Produces: infer.Product{Type: "z"}, Requires: []infer.Requirement{
			{Type: "f1", Subject: "fix"}, {Type: "f2", Subject: "fix"}, {Type: "f3", Subject: "fix"}, {Type: "u"},
		}}
		e := engine(t, infer.DefaultConfig(), rule)
		s := store(t)
		for _, f := range []knowledge.Fact{
			{ID: "a1", Type: "f1", Subject: "fix", Confidence: 0.9, Source: "observed"},
			{ID: "a2", Type: "f2", Subject: "fix", Confidence: 0.9, Source: "observed"},
			{ID: "a3", Type: "f3", Subject: "fix", Confidence: 0.9, Source: "observed"},
			{ID: "u-p", Type: "u", Subject: "p", Confidence: 0.9, Source: "observed"},
			{ID: "u-q", Type: "u", Subject: "q", Confidence: 0.9, Source: "observed"},
		} {
			if _, err := s.Add(f); err != nil {
				t.Fatal(err)
			}
		}
		run(t, e, s, 0)
		for subject, premise := range map[string]string{"p": "u-p", "q": "u-q"} {
			got, ok := s.Get("inferred:r:" + subject)
			want := []string{"a1", "a2", "a3", premise}
			if !ok || !slices.Equal(got.Prov.Premises, want) {
				t.Errorf("subject %s: premises %v, want %v", subject, got.Prov.Premises, want)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L31: product fields.

func TestLaw_L31_ProductFields(t *testing.T) {
	ticks := []knowledge.Tick{math.MinInt32, -7, 0, 1, 41, 1 << 40}
	ttls := []int64{0, 1, 2, 1000, math.MaxInt32}
	for _, now := range ticks {
		for _, ttl := range ttls {
			for _, private := range []bool{false, true} {
				rule := simple("r", "a", "b", 0.75)
				rule.Produces.TTL, rule.Produces.Private, rule.Produces.Payload = ttl, private, map[string]int{"k": 1}
				e := engine(t, infer.DefaultConfig(), rule)
				s := store(t)
				put(t, s, "a", "x", 0.9)
				run(t, e, s, now)
				f, ok := s.Get("inferred:r:x")
				if !ok {
					t.Fatalf("now=%d ttl=%d: nothing derived", now, ttl)
				}
				switch {
				case ttl == 0 && f.Expiry != nil:
					t.Errorf("now=%d ttl=0: Expiry = %d, want none", now, *f.Expiry)
				case ttl > 0 && (f.Expiry == nil || *f.Expiry != now+knowledge.Tick(ttl)):
					t.Errorf("now=%d ttl=%d: Expiry = %v, want %d", now, ttl, f.Expiry, now+knowledge.Tick(ttl))
				}
				if f.Private != private || f.Observed != now || !reflect.DeepEqual(f.Payload, rule.Produces.Payload) {
					t.Errorf("now=%d: private=%v observed=%d payload=%v", now, f.Private, f.Observed, f.Payload)
				}
				// The fact is alive at the tick it was derived and dead exactly at its expiry.
				if n := len(s.Find(knowledge.Query{Type: "b"}, now)); n != 1 {
					t.Errorf("now=%d ttl=%d: %d conclusions visible at derivation", now, ttl, n)
				}
				if ttl > 0 {
					if n := len(s.Find(knowledge.Query{Type: "b"}, now+knowledge.Tick(ttl)-1)); n != 1 {
						t.Errorf("now=%d ttl=%d: not visible one tick before expiry", now, ttl)
					}
					if n := len(s.Find(knowledge.Query{Type: "b"}, now+knowledge.Tick(ttl))); n != 0 {
						t.Errorf("now=%d ttl=%d: still visible at expiry", now, ttl)
					}
				}
			}
		}
	}
}

func TestLaw_L31_HugeTTLSaturatesInsteadOfWrapping(t *testing.T) {
	for _, now := range []knowledge.Tick{1, 1 << 40, math.MaxInt64} {
		rule := simple("r", "a", "b", 0.75)
		rule.Produces.TTL = math.MaxInt64
		e := engine(t, infer.DefaultConfig(), rule)
		s := store(t)
		put(t, s, "a", "x", 0.9)
		run(t, e, s, now)
		f, _ := s.Get("inferred:r:x")
		if f.Expiry == nil || *f.Expiry < now {
			t.Errorf("now=%d: Expiry = %v wrapped to before the derivation tick", now, f.Expiry)
		}
	}
}

// ---------------------------------------------------------------------------
// L32: requirement filters.

func TestLaw_L32_RequirementFiltersBoundaries(t *testing.T) {
	const now = knowledge.Tick(10)
	exp := func(v knowledge.Tick) *knowledge.Tick { return &v }
	below := math.Nextafter(0.5, 0)
	cases := []struct {
		name string
		q    infer.Requirement
		f    knowledge.Fact
		want bool
	}{
		{"store floor is inclusive", infer.Requirement{Type: "a"}, knowledge.Fact{Confidence: 0.2}, true},
		{"just under the store floor", infer.Requirement{Type: "a"}, knowledge.Fact{Confidence: math.Nextafter(0.2, 0)}, false},
		{"explicit floor is inclusive", infer.Requirement{Type: "a", MinConfidence: ptr(0.5)}, knowledge.Fact{Confidence: 0.5}, true},
		{"just under an explicit floor", infer.Requirement{Type: "a", MinConfidence: ptr(0.5)}, knowledge.Fact{Confidence: below}, false},
		{"explicit floor above the store floor rejects a middling fact", infer.Requirement{Type: "a", MinConfidence: ptr(0.9)}, knowledge.Fact{Confidence: 0.5}, false},
		{"explicit zero floor overrides the store floor", infer.Requirement{Type: "a", MinConfidence: ptr(0.0)}, knowledge.Fact{Confidence: 0.05}, true},
		{"zero confidence passes an explicit zero floor", infer.Requirement{Type: "a", MinConfidence: ptr(0.0)}, knowledge.Fact{Confidence: 0}, true},
		{"floor of one needs certainty", infer.Requirement{Type: "a", MinConfidence: ptr(1.0)}, knowledge.Fact{Confidence: 1}, true},
		{"floor of one rejects almost certain", infer.Requirement{Type: "a", MinConfidence: ptr(1.0)}, knowledge.Fact{Confidence: math.Nextafter(1, 0)}, false},
		{"source in the list", infer.Requirement{Type: "a", Sources: []string{"relayed", "observed"}}, knowledge.Fact{Confidence: 0.9}, true},
		{"source not in the list", infer.Requirement{Type: "a", Sources: []string{"relayed"}}, knowledge.Fact{Confidence: 0.9}, false},
		{"empty sources means any", infer.Requirement{Type: "a", Sources: []string{}}, knowledge.Fact{Confidence: 0.9}, true},
		{"expiry equal to now is expired", infer.Requirement{Type: "a"}, knowledge.Fact{Confidence: 0.9, Expiry: exp(now)}, false},
		{"expiry after now is live", infer.Requirement{Type: "a"}, knowledge.Fact{Confidence: 0.9, Expiry: exp(now + 1)}, true},
		{"expiry before now is expired", infer.Requirement{Type: "a"}, knowledge.Fact{Confidence: 0.9, Expiry: exp(now - 1)}, false},
		{"wrong type", infer.Requirement{Type: "other"}, knowledge.Fact{Confidence: 0.9}, false},
		{"fixed subject matches", infer.Requirement{Type: "a", Subject: "x"}, knowledge.Fact{Confidence: 0.9}, true},
		{"fixed subject differs", infer.Requirement{Type: "a", Subject: "y"}, knowledge.Fact{Confidence: 0.9}, false},
		{"matching is case sensitive", infer.Requirement{Type: "A"}, knowledge.Fact{Confidence: 0.9}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := c.f
			f.Type, f.Subject, f.Source = "a", "x", "observed"
			rule := infer.Rule{ID: "r", Requires: []infer.Requirement{c.q}, Produces: infer.Product{Type: "z", Subject: "out"}, Confidence: 0.5}
			e := engine(t, infer.DefaultConfig(), rule)
			s := store(t)
			if _, err := s.Add(f); err != nil {
				t.Fatal(err)
			}
			if got := len(run(t, e, s, now).Derived) == 1; got != c.want {
				t.Errorf("fired = %v, want %v", got, c.want)
			}
		})
	}

	t.Run("a weak or expired premise is ignored when a strong one exists", func(t *testing.T) {
		rule := infer.Rule{ID: "r", Requires: []infer.Requirement{{Type: "a", MinConfidence: ptr(0.5)}}, Produces: infer.Product{Type: "z"}, Confidence: 0.5}
		e := engine(t, infer.DefaultConfig(), rule)
		s := store(t)
		for _, f := range []knowledge.Fact{
			{ID: "weak", Type: "a", Subject: "x", Confidence: 0.4, Source: "observed"},
			{ID: "dead", Type: "a", Subject: "x", Confidence: 1, Source: "observed", Expiry: exp(now)},
			{ID: "live", Type: "a", Subject: "x", Confidence: 0.5, Source: "observed"},
		} {
			if _, err := s.Add(f); err != nil {
				t.Fatal(err)
			}
		}
		run(t, e, s, now)
		got, _ := s.Get("inferred:r:x")
		if !slices.Equal(got.Prov.Premises, []string{"live"}) {
			t.Errorf("premises %v, want [live]", got.Prov.Premises)
		}
	})

	t.Run("random single-requirement rules fire exactly for the matching subjects", func(t *testing.T) {
		fired := 0
		for seed := int64(0); seed < 400; seed++ {
			r := rand.New(rand.NewSource(seed))
			floor := lwPick(r, lwFloors)
			q := infer.Requirement{Type: lwPick(r, lwObsTypes)}
			if r.Intn(2) == 0 {
				q.MinConfidence = ptr(lwPick(r, lwMinConfs))
			}
			if r.Intn(2) == 0 {
				q.Sources = []string{lwPick(r, lwSources)}
			}
			rule := infer.Rule{ID: "r", Requires: []infer.Requirement{q}, Produces: infer.Product{Type: "z"}, Confidence: 0.5}
			e := engine(t, infer.DefaultConfig(), rule)
			s := lwNewStore(floor)
			want := map[string]bool{}
			for range 3 + r.Intn(6) {
				f := lwFact(r, now)
				f.Type = lwPick(r, lwObsTypes)
				if _, err := s.Add(f); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range s.All() {
				if lwMatch(f, q, floor, now) {
					want["inferred:r:"+f.Subject] = true
				}
			}
			res := run(t, e, s, now)
			if len(res.Derived) != len(want) {
				t.Fatalf("seed %d: derived %v, want %v", seed, ids(res), want)
			}
			for _, d := range res.Derived {
				if !want[d.ID] {
					t.Fatalf("seed %d: unexpected %s", seed, d.ID)
				}
			}
			fired += len(want)
		}
		if fired == 0 {
			t.Error("vacuous: no rule ever fired")
		}
	})
}

// ---------------------------------------------------------------------------
// L33: Run(nil) and a product type that the store rejects.

func TestLaw_L33_NilStore(t *testing.T) {
	var runs []runEvent
	var done []time.Duration
	tick := time.Unix(0, 0)
	e, err := infer.New(infer.DefaultConfig(), []infer.Rule{simple("r", "a", "b", 0.5)},
		infer.WithHooks(infer.Hooks{
			OnRun:     func(r infer.Result, err error) { runs = append(runs, runEvent{r, err}) },
			OnRunDone: func(d time.Duration) { done = append(done, d) },
		}),
		infer.WithClock(func() time.Time { tick = tick.Add(time.Second); return tick }))
	if err != nil {
		t.Fatal(err)
	}
	res, err := e.Run(nil, 0)
	if !errors.Is(err, infer.ErrNilStore) {
		t.Fatalf("err = %v, want ErrNilStore", err)
	}
	if !reflect.DeepEqual(res, infer.Result{}) {
		t.Errorf("result = %+v, want zero", res)
	}
	if len(runs) != 1 || !errors.Is(runs[0].err, infer.ErrNilStore) || !reflect.DeepEqual(runs[0].res, infer.Result{}) {
		t.Errorf("OnRun calls = %+v, want one with the zero Result and ErrNilStore", runs)
	}
	if len(done) != 1 || done[0] != time.Second {
		t.Errorf("OnRunDone calls = %v, want one of 1s (two clock reads)", done)
	}
}

func TestLaw_L33_SeparatorInProductSurfacesFromRunNotNew(t *testing.T) {
	const sep = "\x1f"
	bad := []infer.Rule{
		{ID: "bad-type", Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "b" + sep}, Confidence: 0.5},
		{ID: "bad-subject", Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "b", Subject: sep + "s"}, Confidence: 0.5},
	}
	rules := append(slices.Clone(bad), simple("good", "a", "c", 0.5))
	cfg := infer.DefaultConfig()
	cfg.MaxPasses = 3
	e, err := infer.New(cfg, rules)
	if err != nil {
		t.Fatalf("New must not validate store identity rules: %v", err)
	}
	s := store(t)
	put(t, s, "a", "x", 0.9)
	res, err := e.Run(s, 0)
	if !errors.Is(err, knowledge.ErrInvalidFact) {
		t.Fatalf("err = %v, want ErrInvalidFact", err)
	}
	if n := strings.Count(err.Error(), "\n") + 1; n != 2 {
		t.Errorf("%d errors joined, want 2 (one per bad rule):\n%v", n, err)
	}
	if !slices.Equal(ids(res), []string{"inferred:good:x"}) {
		t.Errorf("derived %v, want the good rule's fact despite the errors", ids(res))
	}
	if res.Passes != 1 || res.Truncated {
		t.Errorf("a failed pass ends the run: %+v", res)
	}
}

// ---------------------------------------------------------------------------
// L34: by_rule counts, pass bounds, truncation flag and logging.

type lwRecord struct {
	level slog.Level
	msg   string
	attrs map[string]any
}

type lwHandler struct{ recs *[]lwRecord }

func (lwHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h lwHandler) Handle(_ context.Context, r slog.Record) error {
	rec := lwRecord{level: r.Level, msg: r.Message, attrs: map[string]any{}}
	r.Attrs(func(a slog.Attr) bool { rec.attrs[a.Key] = a.Value.Any(); return true })
	*h.recs = append(*h.recs, rec)
	return nil
}
func (h lwHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h lwHandler) WithGroup(string) slog.Handler      { return h }

func TestLaw_L34_RunAccounting(t *testing.T) {
	var recs []lwRecord
	truncatedRuns, multiPass := 0, 0
	run := func(w *world, r *rand.Rand) (string, error) {
		recs = recs[:0]
		desc, err := lwOpRun(w, r)
		if err != nil {
			return desc, err
		}
		res, maxP := w.last, w.sc.cfg.MaxPasses
		if res.Passes < 1 || res.Passes > maxP {
			return desc, fmt.Errorf("Passes = %d outside [1,%d]", res.Passes, maxP)
		}
		if res.Truncated && (maxP < 2 || res.Passes != maxP || len(res.Derived) == 0) {
			return desc, fmt.Errorf("Truncated with max_passes %d, passes %d, derived %d", maxP, res.Passes, len(res.Derived))
		}
		if res.Passes > 1 {
			multiPass++
		}
		var debug, warnTrunc, warnErr int
		var line lwRecord
		for _, rec := range recs {
			switch {
			case rec.level == slog.LevelDebug && rec.msg == "infer run":
				debug++
				line = rec
			case rec.level == slog.LevelWarn && rec.msg == "infer run truncated":
				warnTrunc++
			case rec.level == slog.LevelWarn:
				warnErr++
			}
		}
		if debug != 1 || warnErr != 0 || warnTrunc != b2i(res.Truncated) {
			return desc, fmt.Errorf("log lines: %d debug, %d truncation warns (truncated=%v), %d other warns", debug, warnTrunc, res.Truncated, warnErr)
		}
		if line.attrs["passes"] != int64(res.Passes) || line.attrs["derived"] != int64(len(res.Derived)) || line.attrs["truncated"] != res.Truncated {
			return desc, fmt.Errorf("debug line %v disagrees with %+v", line.attrs, res)
		}
		byRule, _ := line.attrs["by_rule"].(map[string]int)
		sum := 0
		for rule, n := range byRule {
			if n <= 0 {
				return desc, fmt.Errorf("by_rule lists %q with %d", rule, n)
			}
			sum += n
			count := 0
			for _, d := range res.Derived {
				if ru, ok := w.ruleOf(d.ID); ok && ru.ID == rule {
					count++
				}
			}
			if count != n {
				return desc, fmt.Errorf("by_rule[%q] = %d, but %d derived facts belong to it", rule, n, count)
			}
		}
		if sum != len(res.Derived) {
			return desc, fmt.Errorf("by_rule sums to %d, Derived has %d", sum, len(res.Derived))
		}
		if res.Truncated {
			truncatedRuns++
		}
		return desc, nil
	}
	lawtest.Run(t, lawtest.Law[*world]{
		Name: "L34",
		Setup: func(r *rand.Rand) *world {
			sc := lwScenario(r, true, true, lwPick(r, []int{1, 2, 3, 6}))
			if sc.cfg.MaxPasses < 3 {
				// A three-rule chain cannot finish in fewer passes, so truncation is
				// reached by construction and not only by a lucky random rule set.
				sc.rules = append(sc.rules,
					infer.Rule{ID: "c1", Confidence: 1, Requires: []infer.Requirement{{Type: "t0"}}, Produces: infer.Product{Type: "p0"}},
					infer.Rule{ID: "c2", Confidence: 1, Requires: []infer.Requirement{{Type: "p0"}}, Produces: infer.Product{Type: "p1"}},
					infer.Rule{ID: "c3", Confidence: 1, Requires: []infer.Requirement{{Type: "p1"}}, Produces: infer.Product{Type: "t1"}})
			}
			return lwNewWorld(sc, infer.WithLogger(slog.New(lwHandler{recs: &recs})))
		},
		Actions: lwActions(map[string]int{"add": 6, "advance": 2, "run": 5},
			map[string]lwOp{"add": lwOpAdd, "advance": lwOpAdvance, "run": run}),
	}, lawtest.WithMinSteps(1500))
	lwGuard(t, "a multi-pass run", &multiPass)
	lwGuard(t, "a truncated run", &truncatedRuns)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestLaw_L34_EmptyEngineStillRunsOnePass(t *testing.T) {
	cfg := infer.DefaultConfig()
	cfg.MaxPasses = 5
	e, err := infer.New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	s := store(t)
	put(t, s, "a", "x", 0.9)
	res := run(t, e, s, 0)
	if res.Passes != 1 || len(res.Derived) != 0 || res.Truncated {
		t.Errorf("result = %+v, want one pass, nothing derived, not truncated", res)
	}
}
