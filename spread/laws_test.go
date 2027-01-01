package spread_test

// Behavioural laws of the spread package. Each TestLaw_<ID>_<Name> protects one
// promise of doc/specs/spreading-and-inference.md (part A) over random worlds
// of holders, facts, filters and transforms, built with internal/lawtest. A
// failure prints a seed; replay it with LAW_SEED=<n>.

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"math/rand"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Whealinghold/rumour_mill/internal/lawtest"
	"github.com/Whealinghold/rumour_mill/knowledge"
	"github.com/Whealinghold/rumour_mill/logic"
	"github.com/Whealinghold/rumour_mill/spread"
)

// ---------------------------------------------------------------------------
// Shared world
// ---------------------------------------------------------------------------

// lawHolder is a minimal spread.Holder; a nil kb means "cannot receive".
type lawHolder struct {
	id string
	kb *knowledge.Store
}

func (h *lawHolder) ID() string                  { return h.id }
func (h *lawHolder) Knowledge() *knowledge.Store { return h.kb }

// lawOther is a second holder type, for holder-type mismatch laws.
type lawOther struct{ lawHolder }

// lawStats counts events across the sequences of one law so that a law whose
// generators never reach the interesting case fails instead of passing vacuously.
type lawStats struct{ n map[string]int }

func (s *lawStats) add(key string, v int) {
	if s == nil {
		return
	}
	if s.n == nil {
		s.n = map[string]int{}
	}
	s.n[key] += v
}

func (s *lawStats) need(t *testing.T, key string, atLeast int) {
	t.Helper()
	if os.Getenv("LAW_SEED") != "" { // a replay runs one sequence only
		return
	}
	if got := s.n[key]; got < atLeast {
		t.Errorf("law is vacuous: %q happened %d times, want at least %d", key, got, atLeast)
	}
}

// lawCapture is one Add made on a holder's store, as seen by its OnAdd hook.
type lawCapture struct {
	to   string
	fact knowledge.Fact
	res  knowledge.AddResult
}

// lawRec records what the recording filter (always first) saw.
type lawRec struct{ seen []lawSeen }

type lawSeen struct {
	listener, fact string
	now            knowledge.Tick
}

type lawWorld struct {
	cfg    spread.Config
	kc     knowledge.Config
	sp     *spread.Spreader
	hs     []*lawHolder
	bare   *lawHolder // no store
	twinKB *knowledge.Store
	now    knowledge.Tick
	caps   []lawCapture
	rec    lawRec
	spOpts []spread.Option
	origin map[string]float64 // highest first-hand confidence ever taught per fact ID
	privN  int
	owner  map[string]string // private fact ID -> owning holder
	stats  *lawStats
}

func lawKC() knowledge.Config {
	c := knowledge.DefaultConfig()
	c.SourceRanks["witnessed"] = 2 // equal to "relayed"
	return c
}

func lawSpreadCfg(r *rand.Rand) spread.Config {
	c := spread.DefaultConfig()
	c.DecayFactor = lawtest.Pick(r, []float64{1, 0.9, 0.8, 0.5, 0.25})
	c.MinConfidence = lawtest.Pick(r, []float64{0, 0.1, 0.2, 0.25, 0.5})
	c.MinSourceConfidence = lawtest.Pick(r, []float64{0, 0.2, 0.3, 0.5})
	c.MaxHops = lawtest.Pick(r, []int{0, 0, 1, 2, 3})
	c.SkipBackToSource = lawtest.Chance(r, 0.5)
	return c
}

// newLawWorld builds n holders with recording stores and a Spreader whose first
// filter records every encounter and lets it through.
func newLawWorld(n int, cfg spread.Config, stats *lawStats, spOpts []spread.Option, stOpts ...knowledge.Option) *lawWorld {
	return newLawWorldKC(n, lawKC(), cfg, stats, spOpts, stOpts...)
}

func newLawWorldKC(n int, kc knowledge.Config, cfg spread.Config, stats *lawStats, spOpts []spread.Option, stOpts ...knowledge.Option) *lawWorld {
	w := &lawWorld{cfg: cfg, kc: kc, now: 10, origin: map[string]float64{}, owner: map[string]string{}, stats: stats, spOpts: spOpts}
	mk := func(id string) *lawHolder {
		opts := append([]knowledge.Option{knowledge.WithHooks(knowledge.Hooks{OnAdd: func(f knowledge.Fact, res knowledge.AddResult) {
			w.caps = append(w.caps, lawCapture{to: id, fact: f, res: res})
		}})}, stOpts...)
		kb, err := knowledge.NewStore(w.kc, opts...)
		if err != nil {
			panic(err)
		}
		return &lawHolder{id: id, kb: kb}
	}
	for i := range n {
		w.hs = append(w.hs, mk(fmt.Sprintf("h%d", i)))
	}
	w.twinKB = mk("twin").kb
	w.bare = &lawHolder{id: "bare"}
	recorder := spread.WithFilter(func(e spread.Encounter) bool {
		w.rec.seen = append(w.rec.seen, lawSeen{e.Listener.ID(), e.Fact.ID, e.Now})
		return true
	})
	sp, err := spread.New(cfg, append([]spread.Option{recorder}, spOpts...)...)
	if err != nil {
		panic(err)
	}
	w.sp = sp
	return w
}

// clone copies every store of w into a fresh world with another config.
func (w *lawWorld) clone(cfg spread.Config, spOpts ...spread.Option) *lawWorld {
	c := newLawWorld(len(w.hs), cfg, nil, spOpts)
	c.now = w.now
	for i, h := range w.hs {
		for _, f := range h.kb.All() {
			if _, err := c.hs[i].kb.Add(f); err != nil {
				panic(err)
			}
		}
	}
	return c
}

func (w *lawWorld) snapshot() [][]knowledge.Fact {
	out := make([][]knowledge.Fact, len(w.hs))
	for i, h := range w.hs {
		out[i] = h.kb.All()
	}
	return out
}

func (w *lawWorld) rank(source string) int {
	if r, ok := w.kc.SourceRanks[source]; ok {
		return r
	}
	return w.kc.UnrankedRank
}

type lawFactSpec struct{ id, typ, subj, disc string }

// The ID fixes the identity (type, subject), so random facts never collide by
// accident; subject and discriminator include the empty string.
var lawFactPool = []lawFactSpec{
	{"f0", "ta", "s0", ""}, {"f1", "ta", "s1", ""}, {"f2", "tb", "s0", "d"},
	{"f3", "tb", "", ""}, {"f4", "tc", "s2", "x"}, {"f5", "tc", "s2", "y"},
}

// Ties, boundaries and exact binary fractions, so decay products are exact.
var lawConfs = []float64{0, 0.1, 0.2, 0.25, 0.3, 0.5, 0.5, 0.75, 0.9, 1}

type lawGen struct {
	relayedHops bool // some facts arrive already relayed, with hops and a From
	private     bool
	expiry      bool
	premises    bool
	sources     []string
}

func (g lawGen) pickSource(r *rand.Rand) string {
	if len(g.sources) == 0 {
		return lawtest.Pick(r, []string{"observed", "observed", "witnessed", "derived"})
	}
	return lawtest.Pick(r, g.sources)
}

func (w *lawWorld) randFact(r *rand.Rand, g lawGen) knowledge.Fact {
	sp := lawtest.Pick(r, lawFactPool)
	f := knowledge.Fact{
		ID: sp.id, Type: sp.typ, Subject: sp.subj, Discriminator: sp.disc,
		Payload: r.Intn(3), Confidence: lawtest.Pick(r, lawConfs), Source: g.pickSource(r),
		Observed: w.now - knowledge.Tick(r.Intn(3)),
	}
	if g.expiry && r.Intn(3) == 0 {
		e := w.now - 1 + knowledge.Tick(r.Intn(5)) // now-1 .. now+3: includes == now
		f.Expiry = &e
	}
	if g.private && r.Intn(4) == 0 {
		f.Private = true
	}
	if g.relayedHops && r.Intn(2) == 0 {
		f.Source = "relayed"
		f.Prov = knowledge.Provenance{From: lawtest.Pick(r, w.hs).id, Hops: 1 + r.Intn(4), EventID: "ev"}
	}
	if g.premises && r.Intn(3) == 0 {
		f.Source = "derived"
		f.Prov.Premises = []string{"p1", "p2"}
	}
	if r.Intn(4) == 0 {
		f.FadedAt = knowledge.Tick(r.Intn(5))
	}
	return f
}

func (w *lawWorld) teach(r *rand.Rand, g lawGen) (string, error) {
	h := lawtest.Pick(r, w.hs)
	f := w.randFact(r, g)
	desc := fmt.Sprintf("Teach(%s, %s conf=%v src=%s hops=%d from=%q)", h.id, f.ID, f.Confidence, f.Source, f.Prov.Hops, f.Prov.From)
	if _, err := h.kb.Add(f); err != nil {
		if errors.Is(err, knowledge.ErrIdentityMismatch) { // a conflicting fact was taught earlier; nothing changed
			return desc, fmt.Errorf("%w: %w", err, lawtest.ErrSkip)
		}
		return desc, err
	}
	if o, ok := w.origin[f.ID]; f.Prov.Hops == 0 && (!ok || f.Confidence > o) {
		w.origin[f.ID] = f.Confidence
	}
	return desc, nil
}

// teachConflict reuses a pool ID with another type, so spreading it to a holder
// that knows the real one is a store error (ErrIdentityMismatch).
func (w *lawWorld) teachConflict(r *rand.Rand) (string, error) {
	h := lawtest.Pick(r, w.hs)
	sp := lawtest.Pick(r, lawFactPool)
	desc := fmt.Sprintf("TeachConflict(%s, %s)", h.id, sp.id)
	_, err := h.kb.Add(knowledge.Fact{ID: sp.id, Type: sp.typ + "-other", Subject: sp.subj, Confidence: 1, Source: "observed"})
	if err != nil {
		return desc, fmt.Errorf("%w: %w", err, lawtest.ErrSkip)
	}
	return desc, nil
}

func (w *lawWorld) tick(r *rand.Rand) (string, error) {
	d := knowledge.Tick(r.Intn(3))
	w.now += d
	return fmt.Sprintf("Tick(+%d -> %d)", d, w.now), nil
}

type lawListeners struct{ withNil, withBare, withTwin bool }

func (w *lawWorld) listeners(r *rand.Rand, teller *lawHolder, lo lawListeners) []spread.Holder {
	k := r.Intn(len(w.hs) + 3)
	out := make([]spread.Holder, 0, k)
	for range k {
		switch x := r.Intn(12); {
		case x == 0 && lo.withNil:
			out = append(out, nil)
		case x == 1 && lo.withBare:
			out = append(out, w.bare)
		case x == 2 && lo.withTwin:
			out = append(out, &lawHolder{id: teller.id, kb: w.twinKB})
		default:
			out = append(out, lawtest.Pick(r, w.hs)) // may be the teller, may repeat
		}
	}
	return out
}

func lawIDs(ls []spread.Holder) string {
	var ids []string
	for _, l := range ls {
		if l == nil {
			ids = append(ids, "nil")
		} else {
			ids = append(ids, l.ID())
		}
	}
	return "[" + strings.Join(ids, " ") + "]"
}

// lawValid counts the listeners a Spread offers to: not nil, not the teller's
// ID, with a store.
func lawValid(teller spread.Holder, ls []spread.Holder) int {
	n := 0
	for _, l := range ls {
		if l != nil && l.ID() != teller.ID() && l.Knowledge() != nil {
			n++
		}
	}
	return n
}

// lawStep is one Spread call with everything a check needs.
type lawStep struct {
	teller *lawHolder
	ls     []spread.Holder
	before []knowledge.Fact
	now    knowledge.Tick
	res    spread.Result
	err    error
	caps   []lawCapture
}

type lawCheck func(w *lawWorld, st lawStep) error

func (w *lawWorld) doSpread(r *rand.Rand, lo lawListeners) (lawStep, string) {
	teller := lawtest.Pick(r, w.hs)
	ls := w.listeners(r, teller, lo)
	st := lawStep{teller: teller, ls: ls, before: teller.kb.All(), now: w.now}
	w.caps, w.rec = nil, lawRec{}
	st.res, st.err = w.sp.Spread(teller, ls, w.now)
	st.caps = w.caps
	w.stats.add("spreads", 1)
	w.stats.add("transfers", len(st.res.Transfers))
	return st, fmt.Sprintf("Spread(%s -> %s, now=%d)", teller.id, lawIDs(ls), w.now)
}

// lawActions is the standard action set: teach, tick and spread with checks.
func lawActions(g lawGen, lo lawListeners, checks ...lawCheck) []lawtest.Action[*lawWorld] {
	return []lawtest.Action[*lawWorld]{
		{Name: "teach", Weight: 5, Run: func(w *lawWorld, r *rand.Rand) (string, error) { return w.teach(r, g) }},
		{Name: "tick", Weight: 2, Run: func(w *lawWorld, r *rand.Rand) (string, error) { return w.tick(r) }},
		{Name: "spread", Weight: 7, Run: func(w *lawWorld, r *rand.Rand) (string, error) {
			st, desc := w.doSpread(r, lo)
			for _, c := range checks {
				if err := c(w, st); err != nil {
					return desc, err
				}
			}
			return desc, nil
		}},
	}
}

// lawClassify is the oracle for which of the teller's facts are offered and why
// the rest are withheld, straight from spec A4 step 2.
func lawClassify(facts []knowledge.Fact, cfg spread.Config, now knowledge.Tick) (offers []knowledge.Fact, wh spread.Withheld) {
	for _, f := range facts {
		switch {
		case f.Expiry != nil && *f.Expiry <= now:
			wh.Expired++
		case f.Confidence < cfg.MinSourceConfidence:
			wh.BelowSourceConfidence++
		case f.Private:
			wh.Private++
		case cfg.MaxHops > 0 && f.Prov.Hops >= cfg.MaxHops:
			wh.MaxHops++
		default:
			offers = append(offers, f)
		}
	}
	slices.SortFunc(offers, func(a, b knowledge.Fact) int {
		return cmp.Or(cmp.Compare(b.Confidence, a.Confidence), strings.Compare(a.ID, b.ID))
	})
	return offers, wh
}

func lawHash(parts ...string) uint32 {
	h := fnv.New32a()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return h.Sum32()
}

// lawFilter rejects a deterministic quarter of (teller, listener, fact) triples.
func lawFilter(variant string) logic.Condition[spread.Encounter] {
	return func(e spread.Encounter) bool {
		return lawHash(variant, e.Teller.ID(), e.Listener.ID(), e.Fact.ID)%4 != 0
	}
}

func lawFilterOpts(r *rand.Rand) []spread.Option {
	if lawtest.Chance(r, 0.5) {
		return []spread.Option{spread.WithFilter(lawFilter("w"))}
	}
	return nil
}

func lawDroppedTotal(d spread.Dropped) int {
	n := 0
	d.Each(func(_ string, c int) { n += c })
	return n
}

func lawWithheldTotal(w spread.Withheld) int {
	n := 0
	w.Each(func(_ string, c int) { n += c })
	return n
}

func lawErrCount(err error) int {
	if err == nil {
		return 0
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return len(j.Unwrap())
	}
	return 1
}

func lawNear(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func lawTellerFact(st lawStep, id string) (knowledge.Fact, bool) {
	for _, f := range st.before {
		if f.ID == id {
			return f, true
		}
	}
	return knowledge.Fact{}, false
}

// Transforms shared by the laws. All are pure functions of their arguments.
func lawLowerTransform(_ spread.Encounter, d knowledge.Fact) knowledge.Fact {
	d.Confidence *= 0.5
	return d
}

func lawRaiseTransform(_ spread.Encounter, d knowledge.Fact) knowledge.Fact {
	d.Confidence = d.Confidence*3 + 0.05 // often above 1: exercises the clamp
	return d
}

func lawNaNTransform(e spread.Encounter, d knowledge.Fact) knowledge.Fact {
	if lawHash("nan", e.Listener.ID(), e.Fact.ID)%3 == 0 {
		d.Confidence = math.NaN()
	}
	return d
}

// lawForgeTransform tries everything a hostile transform could do to a fact.
func lawForgeTransform(e spread.Encounter, d knowledge.Fact) knowledge.Fact {
	if len(e.Fact.Prov.Premises) > 0 {
		e.Fact.Prov.Premises[0] = "mutated" // documented as forbidden; must not reach any store
	}
	if d.Expiry != nil {
		*d.Expiry += 7
	}
	return knowledge.Fact{
		ID: "forged", Type: "forged-type", Subject: "forged-subject", Discriminator: "forged-disc",
		Payload: "forged-payload", Confidence: d.Confidence, Source: "observed",
		Prov:     knowledge.Provenance{From: "liar", Hops: 0, EventID: "evil", Premises: []string{"x"}},
		Observed: 0, FadedAt: 99, Expiry: d.Expiry, Private: true,
	}
}

var lawTransforms = []spread.Transform{nil, lawLowerTransform, lawForgeTransform, lawNaNTransform, lawRaiseTransform}

// ---------------------------------------------------------------------------
// H8 delivered confidence <= origin * DecayFactor^Hops
// ---------------------------------------------------------------------------

func TestLaw_H8_DecayBound(t *testing.T) {
	bound := func(w *lawWorld, id string, conf float64, hops int) error {
		o, ok := w.origin[id]
		if !ok {
			return fmt.Errorf("fact %s exists but was never taught", id)
		}
		if limit := o * math.Pow(w.cfg.DecayFactor, float64(hops)); conf > limit+1e-9 {
			return fmt.Errorf("fact %s at %d hops has confidence %v > origin %v * %v^%d = %v", id, hops, conf, o, w.cfg.DecayFactor, hops, limit)
		}
		return nil
	}
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H8",
		Setup: func(r *rand.Rand) *lawWorld {
			w := newLawWorld(3+r.Intn(3), lawSpreadCfg(r), stats, lawFilterOpts(r))
			if lawtest.Chance(r, 0.4) {
				w.sp.Transform = lawLowerTransform // lowering never breaks the bound
			}
			return w
		},
		Actions: lawActions(lawGen{expiry: true}, lawListeners{withNil: true}, func(w *lawWorld, st lawStep) error {
			for _, tr := range st.res.Transfers {
				if err := bound(w, tr.FactID, tr.Confidence, tr.Hops); err != nil {
					return fmt.Errorf("transfer to %s: %w", tr.To, err)
				}
				if tr.Hops > 1 {
					stats.add("multi-hop transfers", 1)
				}
			}
			return nil
		}),
		Invariants: []func(*lawWorld) error{func(w *lawWorld) error {
			for _, h := range w.hs {
				for _, f := range h.kb.All() {
					if err := bound(w, f.ID, f.Confidence, f.Prov.Hops); err != nil {
						return fmt.Errorf("%s holds %w", h.id, err)
					}
				}
			}
			return nil
		}},
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "transfers", 300)
	stats.need(t, "multi-hop transfers", 30)
}

func TestLaw_H8_ChainHopsAndConfidence(t *testing.T) {
	cfg := spread.DefaultConfig()
	cfg.DecayFactor, cfg.MinConfidence, cfg.MinSourceConfidence = 0.5, 0, 0
	sp := mustSpreader(t, cfg)
	a, b, c := newPerson("a", kcfg()), newPerson("b", kcfg()), newPerson("c", kcfg())
	give(t, a, "x", 0.8)
	if _, err := sp.Spread(a, holders(b), 1); err != nil {
		t.Fatal(err)
	}
	res, err := sp.Spread(b, holders(c), 2)
	if err != nil {
		t.Fatal(err)
	}
	f, ok := got(t, c, "x")
	if !ok || f.Prov.Hops != 2 || f.Prov.From != "b" || !lawNear(f.Confidence, 0.2) || len(res.Transfers) != 1 || res.Transfers[0].Hops != 2 {
		t.Fatalf("A->B->C: got %+v transfers %+v, want hops 2 from b at confidence 0.2", f, res.Transfers)
	}
}

// ---------------------------------------------------------------------------
// H9 Spread never changes the teller's store
// ---------------------------------------------------------------------------

func TestLaw_H9_TellerStoreUntouched(t *testing.T) {
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H9",
		Setup: func(r *rand.Rand) *lawWorld {
			w := newLawWorld(3+r.Intn(3), lawSpreadCfg(r), stats, lawFilterOpts(r))
			w.sp.Transform = lawtest.Pick(r, lawTransforms) // forge mutates Premises and Expiry in place
			return w
		},
		Actions: lawActions(lawGen{expiry: true, private: true, premises: true, relayedHops: true}, lawListeners{withNil: true, withBare: true, withTwin: true},
			func(w *lawWorld, st lawStep) error {
				if after := st.teller.kb.All(); !reflect.DeepEqual(after, st.before) {
					return fmt.Errorf("teller %s store changed:\n before %+v\n after  %+v", st.teller.id, st.before, after)
				}
				for _, c := range st.caps {
					if c.to == st.teller.id {
						return fmt.Errorf("teller's store received an Add of %s during its own Spread", c.fact.ID)
					}
				}
				for _, f := range st.before {
					if len(f.Prov.Premises) > 0 {
						stats.add("premises facts held by tellers", 1)
					}
				}
				return nil
			}),
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "transfers", 300)
	stats.need(t, "premises facts held by tellers", 30)
}

// ---------------------------------------------------------------------------
// H10 a Private fact never reaches another holder
// ---------------------------------------------------------------------------

func TestLaw_H10_PrivateNeverLeaves(t *testing.T) {
	stats := &lawStats{}
	leak := func(w *lawWorld) error {
		for _, h := range w.hs {
			for _, f := range h.kb.All() {
				if strings.HasPrefix(f.ID, "priv-") && w.owner[f.ID] != h.id {
					return fmt.Errorf("private fact %s (owner %s) reached %s: %+v", f.ID, w.owner[f.ID], h.id, f)
				}
			}
		}
		return nil
	}
	actions := lawActions(lawGen{expiry: true}, lawListeners{withNil: true, withTwin: true}, func(w *lawWorld, st lawStep) error {
		for _, tr := range st.res.Transfers {
			if strings.HasPrefix(tr.FactID, "priv-") {
				return fmt.Errorf("transfer of private fact %s to %s", tr.FactID, tr.To)
			}
		}
		for _, f := range st.before {
			if f.Private && f.Confidence >= w.cfg.MinSourceConfidence && (f.Expiry == nil || *f.Expiry > st.now) {
				stats.add("would-be-offered private facts", 1)
			}
		}
		return nil
	})
	actions = append(actions, lawtest.Action[*lawWorld]{Name: "teach private", Weight: 4, Run: func(w *lawWorld, r *rand.Rand) (string, error) {
		h := lawtest.Pick(r, w.hs)
		id := fmt.Sprintf("priv-%d", w.privN)
		w.privN++
		w.owner[id] = h.id
		_, err := h.kb.Add(knowledge.Fact{ID: id, Type: "tp", Subject: "s", Confidence: lawtest.Pick(r, []float64{0.5, 0.9, 1}), Source: "observed", Private: true})
		return fmt.Sprintf("TeachPrivate(%s, %s)", h.id, id), err
	}})
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H10",
		Setup: func(r *rand.Rand) *lawWorld {
			cfg := lawSpreadCfg(r)
			if lawtest.Chance(r, 0.5) { // as permissive as possible
				cfg.DecayFactor, cfg.MinConfidence, cfg.MinSourceConfidence, cfg.MaxHops = 1, 0, 0, 0
			}
			w := newLawWorld(3+r.Intn(3), cfg, stats, []spread.Option{spread.WithFilter(func(spread.Encounter) bool { return true })})
			w.sp.Transform = lawtest.Pick(r, lawTransforms)
			return w
		},
		Actions:    actions,
		Invariants: []func(*lawWorld) error{leak},
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "transfers", 300)
	stats.need(t, "would-be-offered private facts", 100)
}

// ---------------------------------------------------------------------------
// H11 expired facts are never offered
// ---------------------------------------------------------------------------

func TestLaw_H11_ExpiredNeverOffered(t *testing.T) {
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H11",
		Setup: func(r *rand.Rand) *lawWorld {
			cfg := lawSpreadCfg(r)
			cfg.MinSourceConfidence, cfg.MinConfidence = 0, 0 // confidence never hides an expired fact
			w := newLawWorld(3+r.Intn(3), cfg, stats, nil)
			w.sp.Transform = lawtest.Pick(r, lawTransforms)
			return w
		},
		Actions: lawActions(lawGen{expiry: true}, lawListeners{}, func(w *lawWorld, st lawStep) error {
			expired := map[string]bool{}
			for _, f := range st.before {
				if f.Expiry != nil && *f.Expiry <= st.now {
					expired[f.ID] = true
					if *f.Expiry == st.now {
						stats.add("expiry exactly now", 1)
					}
				}
			}
			stats.add("expired facts held by tellers", len(expired))
			for _, tr := range st.res.Transfers {
				if expired[tr.FactID] {
					return fmt.Errorf("expired fact %s transferred to %s at %d", tr.FactID, tr.To, st.now)
				}
			}
			for _, s := range w.rec.seen {
				if expired[s.fact] {
					return fmt.Errorf("expired fact %s was offered to %s", s.fact, s.listener)
				}
			}
			for _, c := range st.caps {
				if expired[c.fact.ID] {
					return fmt.Errorf("expired fact %s was added to %s", c.fact.ID, c.to)
				}
			}
			if st.res.Withheld.Expired != len(expired) {
				return fmt.Errorf("Withheld.Expired = %d, want %d", st.res.Withheld.Expired, len(expired))
			}
			return nil
		}),
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "expired facts held by tellers", 100)
	stats.need(t, "expiry exactly now", 20)
	stats.need(t, "transfers", 300)
}

// ---------------------------------------------------------------------------
// H12 provenance cannot be forged
// ---------------------------------------------------------------------------

func TestLaw_H12_ProvenanceCannotBeForged(t *testing.T) {
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H12",
		Setup: func(r *rand.Rand) *lawWorld {
			cfg := lawSpreadCfg(r)
			if lawtest.Chance(r, 0.5) {
				cfg.ReceivedKind = "witnessed" // any configured kind is stamped, not just the default
			}
			w := newLawWorld(3+r.Intn(3), cfg, stats, lawFilterOpts(r))
			w.sp.Transform = lawtest.Pick(r, []spread.Transform{lawForgeTransform, lawForgeTransform, lawLowerTransform, nil})
			return w
		},
		Actions: lawActions(lawGen{expiry: true, premises: true, relayedHops: true}, lawListeners{}, func(w *lawWorld, st lawStep) error {
			if len(st.caps) != len(st.res.Transfers) {
				return fmt.Errorf("%d adds but %d transfers", len(st.caps), len(st.res.Transfers))
			}
			for i, c := range st.caps {
				tf, ok := lawTellerFact(st, c.fact.ID)
				if !ok {
					return fmt.Errorf("%s received %q, which the teller does not hold", c.to, c.fact.ID)
				}
				got := c.fact
				// The Transfer is the record of that very Add.
				if tr := st.res.Transfers[i]; tr.To != c.to || tr.FactID != got.ID || tr.Confidence != got.Confidence || tr.Hops != got.Prov.Hops || tr.Outcome != c.res.Outcome {
					return fmt.Errorf("transfer %+v does not describe the add %+v (%+v)", tr, got, c.res)
				}
				if w.sp.Transform == nil && got.Confidence != tf.Confidence*w.cfg.DecayFactor {
					return fmt.Errorf("without a Transform the copy has confidence %v, want %v * %v", got.Confidence, tf.Confidence, w.cfg.DecayFactor)
				}
				switch {
				case got.Type != tf.Type || got.Subject != tf.Subject || got.Discriminator != tf.Discriminator:
					return fmt.Errorf("identity changed: teller %+v delivered %+v", tf, got)
				case got.Source != w.cfg.ReceivedKind:
					return fmt.Errorf("Source %q, want %q", got.Source, w.cfg.ReceivedKind)
				case got.Prov.From != st.teller.id:
					return fmt.Errorf("Prov.From %q, want teller %q", got.Prov.From, st.teller.id)
				case got.Prov.Hops != tf.Prov.Hops+1:
					return fmt.Errorf("Prov.Hops %d, want teller hops %d + 1", got.Prov.Hops, tf.Prov.Hops)
				case got.Prov.EventID != tf.Prov.EventID:
					return fmt.Errorf("EventID %q, want %q", got.Prov.EventID, tf.Prov.EventID)
				case len(got.Prov.Premises) != 0:
					return fmt.Errorf("premises forwarded: %v", got.Prov.Premises)
				case got.Observed != st.now:
					return fmt.Errorf("Observed %d, want now %d", got.Observed, st.now)
				case got.Private || got.FadedAt != 0:
					return fmt.Errorf("Private=%v FadedAt=%d, want false and 0", got.Private, got.FadedAt)
				}
				stats.add("copies checked", 1)
			}
			for _, h := range w.hs {
				if _, forged := h.kb.Get("forged"); forged {
					return fmt.Errorf("%s holds the forged fact", h.id)
				}
			}
			return nil
		}),
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "copies checked", 300)
}

// ---------------------------------------------------------------------------
// H13 accounting balances
// ---------------------------------------------------------------------------

func TestLaw_H13_AccountingBalances(t *testing.T) {
	stats := &lawStats{}
	actions := lawActions(lawGen{expiry: true, private: true, relayedHops: true}, lawListeners{withNil: true, withBare: true, withTwin: true},
		func(w *lawWorld, st lawStep) error {
			res := st.res
			errs := lawErrCount(st.err)
			if st.err != nil && !errors.Is(st.err, knowledge.ErrIdentityMismatch) {
				return fmt.Errorf("unexpected store error %v", st.err)
			}
			stats.add("store errors", errs)
			if got := len(res.Transfers) + lawDroppedTotal(res.Dropped) + errs; res.Offered != got {
				return fmt.Errorf("Offered %d != transfers %d + dropped %d + store errors %d", res.Offered, len(res.Transfers), lawDroppedTotal(res.Dropped), errs)
			}
			offers, wh := lawClassify(st.before, w.cfg, st.now)
			if res.Withheld != wh {
				return fmt.Errorf("Withheld %+v, want %+v", res.Withheld, wh)
			}
			valid := 0
			for _, l := range st.ls {
				if l != nil && l.ID() != st.teller.id && l.Knowledge() != nil {
					valid++
				}
			}
			if res.Offered != valid*len(offers) {
				return fmt.Errorf("Offered %d, want %d listeners * %d offered facts", res.Offered, valid, len(offers))
			}
			if valid > 0 {
				if n := res.Offered/valid + lawWithheldTotal(res.Withheld); n != len(st.before) {
					return fmt.Errorf("offered facts + withheld = %d, teller holds %d", n, len(st.before))
				}
			}
			return nil
		})
	actions = append(actions, lawtest.Action[*lawWorld]{Name: "teach conflict", Weight: 2, Run: func(w *lawWorld, r *rand.Rand) (string, error) { return w.teachConflict(r) }})
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H13",
		Setup: func(r *rand.Rand) *lawWorld {
			w := newLawWorld(3+r.Intn(3), lawSpreadCfg(r), stats, lawFilterOpts(r))
			w.sp.Transform = lawtest.Pick(r, lawTransforms)
			return w
		},
		Actions: actions,
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "transfers", 300)
	stats.need(t, "store errors", 20)
}

// ---------------------------------------------------------------------------
// H14 gossip settles
// ---------------------------------------------------------------------------

// lawNet is a world with a fixed "who tells whom" graph.
type lawNet struct {
	*lawWorld
	nb     [][]int
	kind   string
	ledger map[string]knowledge.Fact // holder|id -> the first-hand fact as last stored by a teach
}

func newLawNet(r *rand.Rand, kc knowledge.Config, cfg spread.Config, stats *lawStats) *lawNet {
	n := 3 + r.Intn(4)
	net := &lawNet{lawWorld: newLawWorldKC(n, kc, cfg, stats, lawFilterOpts(r)), ledger: map[string]knowledge.Fact{}}
	net.nb = make([][]int, n)
	net.kind = lawtest.Pick(r, []string{"ring", "directed ring", "mesh", "line", "star"})
	for i := range n {
		switch net.kind {
		case "ring":
			net.nb[i] = []int{(i + 1) % n, (i + n - 1) % n}
		case "directed ring":
			net.nb[i] = []int{(i + 1) % n}
		case "mesh":
			for j := range n {
				net.nb[i] = append(net.nb[i], j) // includes i: the teller in its own list
			}
		case "line":
			if i > 0 {
				net.nb[i] = append(net.nb[i], i-1)
			}
			if i < n-1 {
				net.nb[i] = append(net.nb[i], i+1)
			}
		case "star":
			if i == 0 {
				for j := 1; j < n; j++ {
					net.nb[i] = append(net.nb[i], j)
				}
			} else {
				net.nb[i] = []int{0}
			}
		}
	}
	return net
}

// round has every holder tell its neighbours once, in holder order.
func (n *lawNet) round() (changed bool, err error) {
	before := n.snapshot()
	for i, h := range n.hs {
		ls := make([]spread.Holder, len(n.nb[i]))
		for k, j := range n.nb[i] {
			ls[k] = n.hs[j]
		}
		res, err := n.sp.Spread(h, ls, n.now)
		if err != nil {
			return false, err
		}
		n.stats.add("transfers", len(res.Transfers))
	}
	return !reflect.DeepEqual(before, n.snapshot()), nil
}

// settle runs rounds until nothing changes, failing if that takes more than
// maxChanging rounds that changed something.
func (n *lawNet) settle(maxChanging int) error {
	for changing := 0; ; changing++ {
		changed, err := n.round()
		if err != nil {
			return err
		}
		if !changed {
			n.stats.add("settles", 1)
			return nil
		}
		if changing >= maxChanging {
			return fmt.Errorf("%s of %d holders still changing after %d rounds", n.kind, len(n.hs), changing+1)
		}
	}
}

func lawNetActions(sources []string, expiry bool, maxChanging func(n int) int) []lawtest.Action[*lawNet] {
	g := lawGen{expiry: expiry, sources: sources}
	return []lawtest.Action[*lawNet]{
		{Name: "teach", Weight: 4, Run: func(n *lawNet, r *rand.Rand) (string, error) {
			desc, err := n.teach(r, g)
			if err != nil {
				return desc, err
			}
			return desc, nil
		}},
		{Name: "settle", Weight: 3, Run: func(n *lawNet, r *rand.Rand) (string, error) {
			return "Settle(" + n.kind + ")", n.settle(maxChanging(len(n.hs)))
		}},
	}
}

// Precondition (spec A2 Spread doc): ReceivedKind ranks at or below the
// first-hand kinds, and no Transform raises confidence, and stores are unbounded.
func TestLaw_H14_GossipSettles(t *testing.T) {
	t.Run("received kind ranks at or below first-hand", func(t *testing.T) {
		stats := &lawStats{}
		lawtest.Run(t, lawtest.Law[*lawNet]{
			Name:    "H14",
			Setup:   func(r *rand.Rand) *lawNet { return newLawNet(r, lawKC(), lawSpreadCfg(r), stats) },
			Actions: lawNetActions([]string{"observed", "witnessed"}, true, func(n int) int { return n + 1 }),
			CheckFinal: func(n *lawNet) error {
				return n.settle(len(n.hs) + 1) // whatever the last action left, it must settle
			},
		}, lawtest.WithMinSteps(1000))
		stats.need(t, "transfers", 300)
		stats.need(t, "settles", 200)
	})
	// Not required by the spec, but the merge order is a strict (rank, confidence)
	// climb over a finite set, so even a received kind that outranks first-hand
	// ones cannot loop; the bound is looser because rank jumps add changes.
	t.Run("received kind outranks first-hand", func(t *testing.T) {
		stats := &lawStats{}
		lawtest.Run(t, lawtest.Law[*lawNet]{
			Name: "H14 outranking",
			Setup: func(r *rand.Rand) *lawNet {
				kc := lawKC()
				kc.SourceRanks["relayed"] = 9
				return newLawNet(r, kc, lawSpreadCfg(r), stats)
			},
			Actions: lawNetActions([]string{"observed", "witnessed"}, true, func(n int) int { return 3*n + 3 }),
		}, lawtest.WithMinSteps(1000))
	})
}

// With ReceivedKind strictly below the first-hand kind, a listener's first-hand
// fact is never replaced by anything a teller says.
func TestLaw_H14_FirstHandSurvivesSpreading(t *testing.T) {
	stats := &lawStats{}
	first := func(n *lawNet, h *lawHolder, id string) (knowledge.Fact, bool) {
		f, ok := n.ledger[h.id+"|"+id]
		return f, ok
	}
	// No Expiry: a lapsed first-hand copy is replaceable by design (knowledge spec 3.1 step 5); this law is about live ones.
	actions := lawNetActions([]string{"observed"}, false, func(n int) int { return n + 1 })
	teach := actions[0].Run
	actions[0].Run = func(n *lawNet, r *rand.Rand) (string, error) {
		desc, err := teach(n, r)
		// Record what each holder holds first-hand after the teach (an Add may have been rejected).
		for _, h := range n.hs {
			for _, f := range h.kb.All() {
				if f.Source == "observed" {
					n.ledger[h.id+"|"+f.ID] = f
				}
			}
		}
		return desc, err
	}
	lawtest.Run(t, lawtest.Law[*lawNet]{
		Name: "H14 first-hand",
		Setup: func(r *rand.Rand) *lawNet {
			cfg := lawSpreadCfg(r)
			cfg.ReceivedKind = "relayed" // rank 2 < observed 3
			return newLawNet(r, lawKC(), cfg, stats)
		},
		Actions: actions,
		Invariants: []func(*lawNet) error{func(n *lawNet) error {
			for _, h := range n.hs {
				for _, f := range h.kb.All() {
					if f.Source != "observed" {
						continue
					}
					if want, ok := first(n, h, f.ID); !ok || !reflect.DeepEqual(f, want) {
						return fmt.Errorf("%s first-hand %s is %+v, teach left %+v", h.id, f.ID, f, want)
					}
					stats.add("first-hand facts checked", 1)
				}
				for key, want := range n.ledger {
					if id, ok := strings.CutPrefix(key, h.id+"|"); ok {
						if f, held := h.kb.Get(id); !held || !reflect.DeepEqual(f, want) {
							return fmt.Errorf("%s first-hand %s was replaced: now %+v, was %+v", h.id, id, f, want)
						}
					}
				}
			}
			return nil
		}},
	}, lawtest.WithMinSteps(1000))
	stats.need(t, "transfers", 300)
	stats.need(t, "first-hand facts checked", 500)
}

// Documented precondition of suspicion (a): spreading does not protect a
// listener's first-hand fact when ReceivedKind ranks at or above its source; the
// store's merge rules decide. This is configuration, not a bug: see the
// ReceivedKind row of spec A3.
func TestLaw_H14_RelayedOutranksFirstHandOnlyWhenConfiguredSo(t *testing.T) {
	for _, tt := range []struct {
		name         string
		relayedRank  int
		listenerConf float64 // the copy arrives at 0.9 * 0.8 = 0.72
		wantReplaced bool
	}{
		{"relayed ranks below observed", 2, 0.1, false},
		{"equal rank, listener stronger", 3, 0.9, false},
		{"equal rank, listener weaker", 3, 0.6, true},
		{"relayed ranks above observed", 4, 0.99, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			kc := kcfg()
			kc.SourceRanks["relayed"] = tt.relayedRank
			teller, listener := newPerson("teller", kc), newPerson("listener", kc)
			for p, conf := range map[*person]float64{teller: 0.9, listener: tt.listenerConf} {
				if _, err := p.kb.Add(knowledge.Fact{ID: "x", Type: "t", Subject: "s", Confidence: conf, Source: "observed"}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := mustSpreader(t, spread.DefaultConfig()).Spread(teller, holders(listener), 1); err != nil {
				t.Fatal(err)
			}
			f, _ := got(t, listener, "x")
			if replaced := f.Source == "relayed"; replaced != tt.wantReplaced {
				t.Fatalf("listener holds %+v; replaced by the relayed copy = %v, want %v", f, replaced, tt.wantReplaced)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// H15 restriction only shrinks delivery
// ---------------------------------------------------------------------------

// lawRestrict tightens one or more policy knobs. Every change it makes can only
// remove deliveries or lower their confidence.
func lawRestrict(r *rand.Rand, base spread.Config) (c spread.Config, extra []spread.Option, what string) {
	c = base
	var names []string
	for range 5 {
		if !lawtest.Chance(r, 0.3) {
			continue
		}
		switch r.Intn(6) {
		case 0:
			extra = append(extra, spread.WithFilter(lawFilter("h15")))
			names = append(names, "filter")
		case 1:
			c.MinConfidence = min(1, c.MinConfidence+lawtest.Pick(r, []float64{0.05, 0.1, 0.3}))
			names = append(names, fmt.Sprintf("MinConfidence=%v", c.MinConfidence))
		case 2:
			c.DecayFactor *= lawtest.Pick(r, []float64{0.5, 0.9, 1})
			names = append(names, fmt.Sprintf("DecayFactor=%v", c.DecayFactor))
		case 3:
			if c.MaxHops == 0 {
				c.MaxHops = 1 + r.Intn(3)
			} else {
				c.MaxHops = 1 + r.Intn(c.MaxHops)
			}
			names = append(names, fmt.Sprintf("MaxHops=%d", c.MaxHops))
		case 4:
			c.MinSourceConfidence = min(1, c.MinSourceConfidence+lawtest.Pick(r, []float64{0.1, 0.3}))
			names = append(names, fmt.Sprintf("MinSourceConfidence=%v", c.MinSourceConfidence))
		case 5:
			c.SkipBackToSource = true
			names = append(names, "SkipBackToSource")
		}
	}
	if len(names) == 0 {
		c.MinConfidence = min(1, c.MinConfidence+0.1)
		names = append(names, "MinConfidence+0.1")
	}
	return c, extra, strings.Join(names, ", ")
}

func TestLaw_H15_RestrictionOnlyShrinksDelivery(t *testing.T) {
	stats := &lawStats{}
	compare := lawtest.Action[*lawWorld]{Name: "compare", Weight: 8, Run: func(w *lawWorld, r *rand.Rand) (string, error) {
		n := len(w.hs)
		ti := r.Intn(n)
		var idx []int
		for range r.Intn(n + 2) {
			idx = append(idx, r.Intn(n))
		}
		rc, extra, what := lawRestrict(r, w.cfg)
		desc := fmt.Sprintf("Compare(teller h%d, listeners %v, restrict %s)", ti, idx, what)
		ls := func(x *lawWorld) []spread.Holder {
			out := make([]spread.Holder, len(idx))
			for k, i := range idx {
				out[k] = x.hs[i]
			}
			return out
		}
		base := w.clone(w.cfg, w.spOpts...)
		restr := w.clone(rc, append(slices.Clone(w.spOpts), extra...)...)
		rb, errB := base.sp.Spread(base.hs[ti], ls(base), w.now)
		rr, errR := restr.sp.Spread(restr.hs[ti], ls(restr), w.now)
		if errB != nil || errR != nil {
			return desc, fmt.Errorf("store errors %v / %v", errB, errR)
		}
		if rr.Offered > rb.Offered {
			return desc, fmt.Errorf("restricted offered %d > base %d", rr.Offered, rb.Offered)
		}
		if lawWithheldTotal(rr.Withheld) < lawWithheldTotal(rb.Withheld) {
			return desc, fmt.Errorf("restricted withheld %+v < base %+v", rr.Withheld, rb.Withheld)
		}
		best := map[string]float64{}
		for _, tr := range rb.Transfers {
			k := tr.To + "|" + tr.FactID
			if c, ok := best[k]; !ok || tr.Confidence > c {
				best[k] = tr.Confidence
			}
		}
		for _, tr := range rr.Transfers {
			c, ok := best[tr.To+"|"+tr.FactID]
			if !ok {
				return desc, fmt.Errorf("restricted delivered %s to %s, base did not", tr.FactID, tr.To)
			}
			if tr.Confidence > c+1e-9 {
				return desc, fmt.Errorf("restricted delivered %s to %s at %v > base %v", tr.FactID, tr.To, tr.Confidence, c)
			}
		}
		for i := range n {
			for _, f := range restr.hs[i].kb.All() {
				g, ok := base.hs[i].kb.Get(f.ID)
				if !ok {
					return desc, fmt.Errorf("h%d holds %s only in the restricted world", i, f.ID)
				}
				if rf, rg := w.rank(f.Source), w.rank(g.Source); rf > rg || (rf == rg && f.Confidence > g.Confidence+1e-9) {
					return desc, fmt.Errorf("h%d: restricted %+v beats base %+v", i, f, g)
				}
			}
		}
		stats.add("compared", 1)
		stats.add("base transfers", len(rb.Transfers))
		stats.add("dropped by restriction", len(rb.Transfers)-len(rr.Transfers))
		// advance the evolving world with the base policy
		w.caps = nil
		if _, err := w.sp.Spread(w.hs[ti], ls(w), w.now); err != nil {
			return desc, err
		}
		return desc, nil
	}}
	// Facts carry no Expiry: a lapsed stored copy is replaced regardless of policy, which is not what this law compares.
	actions := append(lawActions(lawGen{relayedHops: true}, lawListeners{}), compare)
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H15",
		Setup: func(r *rand.Rand) *lawWorld {
			return newLawWorld(3+r.Intn(3), lawSpreadCfg(r), stats, lawFilterOpts(r))
		},
		Actions: actions,
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "compared", 300)
	stats.need(t, "base transfers", 300)
	stats.need(t, "dropped by restriction", 100)
}

// ---------------------------------------------------------------------------
// H16 a holder is never told its own fact, nor (with SkipBackToSource) one that came from it
// ---------------------------------------------------------------------------

func TestLaw_H16_NoEchoToSource(t *testing.T) {
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "H16",
		Setup: func(r *rand.Rand) *lawWorld {
			return newLawWorld(3+r.Intn(3), lawSpreadCfg(r), stats, lawFilterOpts(r))
		},
		Actions: lawActions(lawGen{expiry: true, relayedHops: true}, lawListeners{withNil: true, withBare: true, withTwin: true},
			func(w *lawWorld, st lawStep) error {
				for _, tr := range st.res.Transfers {
					if tr.To == st.teller.id {
						return fmt.Errorf("teller %s was told %s", st.teller.id, tr.FactID)
					}
				}
				if w.twinKB.Len() != 0 {
					return fmt.Errorf("a listener sharing the teller's ID %s received something", st.teller.id)
				}
				offers, _ := lawClassify(st.before, w.cfg, st.now)
				backPairs := 0
				for _, l := range st.ls {
					if l == nil || l.ID() == st.teller.id || l.Knowledge() == nil {
						continue
					}
					for _, f := range offers {
						if f.Prov.From != "" && f.Prov.From == l.ID() {
							backPairs++
						}
					}
				}
				if w.cfg.SkipBackToSource {
					for _, c := range st.caps {
						if tf, _ := lawTellerFact(st, c.fact.ID); tf.Prov.From != "" && tf.Prov.From == c.to {
							return fmt.Errorf("%s was told %s, which came from it", c.to, c.fact.ID)
						}
					}
					if st.res.Dropped.BackToSource != backPairs {
						return fmt.Errorf("Dropped.BackToSource = %d, want %d", st.res.Dropped.BackToSource, backPairs)
					}
					stats.add("back-to-source drops", backPairs)
				} else {
					if st.res.Dropped.BackToSource != 0 {
						return fmt.Errorf("Dropped.BackToSource = %d with SkipBackToSource off", st.res.Dropped.BackToSource)
					}
					for _, c := range st.caps {
						if tf, _ := lawTellerFact(st, c.fact.ID); tf.Prov.From != "" && tf.Prov.From == c.to {
							stats.add("echoes delivered with skip off", 1)
						}
					}
				}
				return nil
			}),
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "back-to-source drops", 50)
	stats.need(t, "echoes delivered with skip off", 50)
}

// ---------------------------------------------------------------------------
// H35 determinism and H36 observers never change outcomes
// ---------------------------------------------------------------------------

// lawPair runs the same operations, with identically seeded RNGs, on two worlds
// built from the same seed and compares results and stores after every step.
type lawPair struct {
	a, b    *lawWorld
	obs     *lawObs // observers wired into b, or nil
	spreads int
}

type lawObs struct {
	spreads, skips, dones int
	last                  spread.Result
	lastErr               error
	minDone               time.Duration
	clockN                int
	logs                  bytes.Buffer
}

func lawPairActions(stats *lawStats) []lawtest.Action[*lawPair] {
	gen := lawGen{expiry: true, private: true, relayedHops: true, premises: true}
	lo := lawListeners{withNil: true, withBare: true, withTwin: true}
	op := func(name string, weight int, f func(w *lawWorld, r *rand.Rand) (string, spread.Result, error)) lawtest.Action[*lawPair] {
		isSpread := name == "spread"
		return lawtest.Action[*lawPair]{Name: name, Weight: weight, Run: func(p *lawPair, r *rand.Rand) (string, error) {
			seed := r.Int63()
			da, ra, ea := f(p.a, rand.New(rand.NewSource(seed)))
			db, rb, eb := f(p.b, rand.New(rand.NewSource(seed)))
			switch {
			case da != db:
				return da, fmt.Errorf("descriptions differ: %q vs %q", da, db)
			case !reflect.DeepEqual(ra, rb):
				return da, fmt.Errorf("results differ:\n a %+v\n b %+v", ra, rb)
			case fmt.Sprint(ea) != fmt.Sprint(eb):
				return da, fmt.Errorf("errors differ: %v vs %v", ea, eb)
			}
			if isSpread {
				p.spreads++
				if p.obs != nil && (!reflect.DeepEqual(p.obs.last, rb) || fmt.Sprint(p.obs.lastErr) != fmt.Sprint(eb)) {
					return da, fmt.Errorf("OnSpread saw %+v / %v, Spread returned %+v / %v", p.obs.last, p.obs.lastErr, rb, eb)
				}
			}
			return da, nil
		}}
	}
	return []lawtest.Action[*lawPair]{
		op("teach", 5, func(w *lawWorld, r *rand.Rand) (string, spread.Result, error) {
			d, err := w.teach(r, gen)
			return d, spread.Result{}, err
		}),
		op("teach conflict", 1, func(w *lawWorld, r *rand.Rand) (string, spread.Result, error) {
			d, err := w.teachConflict(r)
			if errors.Is(err, lawtest.ErrSkip) {
				err = nil
			}
			return d, spread.Result{}, err
		}),
		op("tick", 2, func(w *lawWorld, r *rand.Rand) (string, spread.Result, error) {
			d, err := w.tick(r)
			return d, spread.Result{}, err
		}),
		op("spread", 8, func(w *lawWorld, r *rand.Rand) (string, spread.Result, error) {
			st, d := w.doSpread(r, lo)
			stats.add("transfers", len(st.res.Transfers))
			stats.add("store errors", lawErrCount(st.err))
			return d, st.res, st.err
		}),
	}
}

func lawPairInvariant(p *lawPair) error {
	if sa, sb := p.a.snapshot(), p.b.snapshot(); !reflect.DeepEqual(sa, sb) {
		return fmt.Errorf("stores differ:\n a %+v\n b %+v", sa, sb)
	}
	return nil
}

// lawBuild makes the world both worlds of a pair start from. observe wires every
// observer the package has: spread hooks, logger and clock, store hooks and logger.
func lawBuild(seed int64, stats *lawStats, obs *lawObs) *lawWorld {
	r := rand.New(rand.NewSource(seed))
	cfg := lawSpreadCfg(r)
	n := 3 + r.Intn(3)
	opts := lawFilterOpts(r)
	tr := lawtest.Pick(r, lawTransforms)
	var stOpts []knowledge.Option
	if obs != nil {
		script := []int64{0, 5, 3, 3, 100, 1}
		opts = append(opts,
			spread.WithHooks(spread.Hooks{
				OnSpread:     func(res spread.Result, err error) { obs.spreads++; obs.last, obs.lastErr = res, err },
				OnSkip:       func(string) { obs.skips++ },
				OnSpreadDone: func(d time.Duration) { obs.dones++; obs.minDone = min(obs.minDone, d) },
			}),
			spread.WithClock(func() time.Time { v := script[obs.clockN%len(script)]; obs.clockN++; return time.Unix(v, 0) }),
			spread.WithLogger(slog.New(slog.NewTextHandler(&obs.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
		)
		stOpts = []knowledge.Option{
			knowledge.WithHooks(knowledge.Hooks{OnAdd: func(knowledge.Fact, knowledge.AddResult) {}, OnAddError: func(knowledge.Fact, string, error) {}}),
			knowledge.WithLogger(slog.New(slog.NewTextHandler(&obs.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))),
			knowledge.WithClock(func() time.Time { obs.clockN++; return time.Unix(int64(obs.clockN), 0) }),
		}
	}
	w := newLawWorld(n, cfg, stats, opts, stOpts...)
	w.sp.Transform = tr
	return w
}

func TestLaw_H35_Determinism(t *testing.T) {
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawPair]{
		Name: "H35",
		Setup: func(r *rand.Rand) *lawPair {
			seed := r.Int63()
			return &lawPair{a: lawBuild(seed, stats, nil), b: lawBuild(seed, stats, nil)}
		},
		Actions:    lawPairActions(stats),
		Invariants: []func(*lawPair) error{lawPairInvariant},
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "transfers", 300)
	stats.need(t, "store errors", 10)
}

func TestLaw_H36_ObserversNeverChangeOutcomes(t *testing.T) {
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawPair]{
		Name: "H36",
		Setup: func(r *rand.Rand) *lawPair {
			seed := r.Int63()
			obs := &lawObs{}
			return &lawPair{a: lawBuild(seed, stats, nil), b: lawBuild(seed, stats, obs), obs: obs}
		},
		Actions:    lawPairActions(stats),
		Invariants: []func(*lawPair) error{lawPairInvariant},
		CheckFinal: func(p *lawPair) error {
			o := p.obs
			if o.spreads != p.spreads || o.dones != p.spreads || o.skips != 0 {
				return fmt.Errorf("after %d Spread calls the hooks fired OnSpread %d, OnSpreadDone %d, OnSkip %d", p.spreads, o.spreads, o.dones, o.skips)
			}
			if o.minDone < 0 {
				return fmt.Errorf("OnSpreadDone saw a negative duration %v", o.minDone)
			}
			if p.spreads > 0 && o.logs.Len() == 0 {
				return errors.New("the logger was never written to, so the observers were not exercised")
			}
			return nil
		},
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "transfers", 300)
}

// ---------------------------------------------------------------------------
// Low-level laws
// ---------------------------------------------------------------------------

// lawHolderWith builds a holder whose store already holds facts.
func lawHolderWith(id string, facts ...knowledge.Fact) *lawHolder {
	kb, err := knowledge.NewStore(lawKC())
	if err != nil {
		panic(err)
	}
	for _, f := range facts {
		if _, err := kb.Add(f); err != nil {
			panic(err)
		}
	}
	return &lawHolder{id: id, kb: kb}
}

func lawFact(id string, conf float64) knowledge.Fact {
	return knowledge.Fact{ID: id, Type: "t" + id, Subject: "s", Confidence: conf, Source: "observed"}
}

// lawPermissive delivers everything: nothing decays or is filtered by confidence.
func lawPermissive() spread.Config {
	c := spread.DefaultConfig()
	c.DecayFactor, c.MinConfidence, c.MinSourceConfidence, c.SkipBackToSource = 1, 0, 0, false
	return c
}

func lawSpread(t *testing.T, cfg spread.Config, teller spread.Holder, ls []spread.Holder, now knowledge.Tick, opts ...spread.Option) (spread.Result, error) {
	t.Helper()
	return mustSpreader(t, cfg, opts...).Spread(teller, ls, now)
}

// ---------------------------------------------------------------------------
// L17 Config.Validate
// ---------------------------------------------------------------------------

func TestLaw_L17_ConfigValidate(t *testing.T) {
	values := []float64{math.Inf(-1), -1, math.Copysign(0, -1), 0, math.SmallestNonzeroFloat64, 0.5, 1, math.Nextafter(1, 2), 2, math.NaN(), math.Inf(1)}
	r := rand.New(rand.NewSource(17))
	invalid, valid := 0, 0
	for range 6000 {
		cfg := spread.Config{
			DecayFactor:         lawtest.Pick(r, values),
			MinConfidence:       lawtest.Pick(r, values),
			MinSourceConfidence: lawtest.Pick(r, values),
			MaxHops:             lawtest.Pick(r, []int{-1 << 40, -1, 0, 1, 1 << 40}),
			ReceivedKind:        lawtest.Pick(r, []string{"", "x", " "}),
			SkipBackToSource:    lawtest.Chance(r, 0.5),
		}
		var bad []string
		if d := cfg.DecayFactor; math.IsNaN(d) || d <= 0 || d > 1 {
			bad = append(bad, "decay_factor")
		}
		if m := cfg.MinConfidence; math.IsNaN(m) || m < 0 || m > 1 {
			bad = append(bad, "min_confidence")
		}
		if m := cfg.MinSourceConfidence; math.IsNaN(m) || m < 0 || m > 1 {
			bad = append(bad, "min_source_confidence")
		}
		if cfg.MaxHops < 0 {
			bad = append(bad, "max_hops")
		}
		if cfg.ReceivedKind == "" {
			bad = append(bad, "received_kind")
		}
		err := cfg.Validate()
		sp, nerr := spread.New(cfg)
		if len(bad) == 0 {
			valid++
			if err != nil || nerr != nil || sp == nil {
				t.Fatalf("%+v should be valid, got %v / %v", cfg, err, nerr)
			}
			continue
		}
		invalid++
		if err == nil || nerr == nil || sp != nil {
			t.Fatalf("%+v should be invalid for %v, got %v / %v / %v", cfg, bad, err, nerr, sp)
		}
		if !errors.Is(nerr, spread.ErrInvalidConfig) || lawErrCount(err) != len(bad) {
			t.Fatalf("%+v: %d problems expected (%v), got %d: %v", cfg, len(bad), bad, lawErrCount(err), err)
		}
		for i, e := range err.(interface{ Unwrap() []error }).Unwrap() {
			if !errors.Is(e, spread.ErrInvalidConfig) || !strings.Contains(e.Error(), bad[i]) {
				t.Fatalf("problem %d is %q, want a wrapped ErrInvalidConfig naming %s", i, e, bad[i])
			}
		}
	}
	if valid < 100 || invalid < 100 {
		t.Fatalf("generator is lopsided: %d valid, %d invalid", valid, invalid)
	}
	zero := spread.Config{}.Validate()
	if zero == nil || lawErrCount(zero) != 2 || !errors.Is(zero, spread.ErrInvalidConfig) {
		t.Fatalf("the zero Config must be invalid for decay_factor and received_kind only, got %v", zero)
	}
	if err := spread.DefaultConfig().Validate(); err != nil {
		t.Fatalf("DefaultConfig must validate: %v", err)
	}
}

// ---------------------------------------------------------------------------
// L18 offer order; transfers follow listener order then offer order
// ---------------------------------------------------------------------------

func TestLaw_L18_OfferOrder(t *testing.T) {
	t.Run("confidence descending then ID ascending", func(t *testing.T) {
		teller := lawHolderWith("t", lawFact("b", 0.5), lawFact("a", 0.5), lawFact("z", 0.9), lawFact("c", 0.5), lawFact("y", 0.9))
		l1, l2 := lawHolderWith("l1"), lawHolderWith("l2")
		res, err := lawSpread(t, lawPermissive(), teller, []spread.Holder{l2, l1, l2}, 1)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, tr := range res.Transfers {
			got = append(got, tr.To+"/"+tr.FactID)
		}
		var want []string
		for _, l := range []string{"l2", "l1", "l2"} {
			for _, f := range []string{"y", "z", "a", "b", "c"} {
				want = append(want, l+"/"+f)
			}
		}
		if !slices.Equal(got, want) {
			t.Fatalf("transfers %v, want %v", got, want)
		}
	})
	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "L18",
		Setup: func(r *rand.Rand) *lawWorld {
			return newLawWorld(3+r.Intn(3), lawPermissive(), stats, nil)
		},
		Actions: lawActions(lawGen{expiry: true, private: true, relayedHops: true}, lawListeners{withNil: true, withBare: true}, func(w *lawWorld, st lawStep) error {
			offers, _ := lawClassify(st.before, w.cfg, st.now)
			var want []string
			for _, l := range st.ls {
				if l == nil || l.ID() == st.teller.id || l.Knowledge() == nil {
					continue
				}
				for _, f := range offers {
					want = append(want, l.ID()+"/"+f.ID)
				}
			}
			var seen, sent []string
			for _, s := range w.rec.seen {
				seen = append(seen, s.listener+"/"+s.fact)
			}
			for _, tr := range st.res.Transfers {
				sent = append(sent, tr.To+"/"+tr.FactID)
			}
			if !slices.Equal(seen, want) {
				return fmt.Errorf("filters saw %v, want %v", seen, want)
			}
			if !slices.Equal(sent, want) {
				return fmt.Errorf("transfers %v, want %v", sent, want)
			}
			for i := 1; i < len(offers); i++ {
				if offers[i-1].Confidence == offers[i].Confidence {
					stats.add("tied confidences", 1)
				}
			}
			return nil
		}),
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "transfers", 300)
	stats.need(t, "tied confidences", 100)
}

// ---------------------------------------------------------------------------
// L19 Withheld counts each fact once, under the first reason that applies
// ---------------------------------------------------------------------------

func TestLaw_L19_WithheldFirstReasonOnly(t *testing.T) {
	const now = knowledge.Tick(10)
	for _, maxHops := range []int{0, 1, 3} {
		t.Run(fmt.Sprintf("MaxHops=%d", maxHops), func(t *testing.T) {
			cfg := spread.DefaultConfig()
			cfg.MinSourceConfidence, cfg.MaxHops = 0.5, maxHops
			teller := lawHolderWith("t")
			var want spread.Withheld
			offered := 0
			for mask := range 16 {
				expired, below, private, atMax := mask&1 != 0, mask&2 != 0, mask&4 != 0, mask&8 != 0
				f := knowledge.Fact{ID: fmt.Sprintf("m%02d", mask), Type: "t", Subject: "s", Source: "observed", Confidence: 0.5, Private: private}
				if below {
					f.Confidence = math.Nextafter(0.5, 0)
				}
				switch {
				case expired:
					e := now - knowledge.Tick(mask%2) // == now, or now-1
					f.Expiry = &e
				case mask%3 == 0:
					e := now + 1
					f.Expiry = &e
				}
				f.Prov.Hops = 2
				if maxHops > 0 {
					f.Prov.Hops = maxHops - 1
					if atMax {
						f.Prov.Hops = maxHops
					}
				} else if atMax {
					f.Prov.Hops = 1 << 20 // no limit: still offered
				}
				if _, err := teller.kb.Add(f); err != nil {
					t.Fatal(err)
				}
				switch {
				case expired:
					want.Expired++
				case below:
					want.BelowSourceConfidence++
				case private:
					want.Private++
				case atMax && maxHops > 0:
					want.MaxHops++
				default:
					offered++
				}
			}
			res, err := lawSpread(t, cfg, teller, []spread.Holder{lawHolderWith("a"), lawHolderWith("b")}, now)
			if err != nil {
				t.Fatal(err)
			}
			if res.Withheld != want {
				t.Fatalf("Withheld = %+v, want %+v", res.Withheld, want)
			}
			if res.Offered != 2*offered || lawWithheldTotal(res.Withheld)+offered != 16 {
				t.Fatalf("Offered %d, want %d; withheld %d + offered facts %d must be 16", res.Offered, 2*offered, lawWithheldTotal(res.Withheld), offered)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// L20 boundaries
// ---------------------------------------------------------------------------

func TestLaw_L20_Boundaries(t *testing.T) {
	one := func(t *testing.T, cfg spread.Config, f knowledge.Fact) (spread.Result, *lawHolder) {
		t.Helper()
		l := lawHolderWith("l")
		res, err := lawSpread(t, cfg, lawHolderWith("t", f), []spread.Holder{l}, 5)
		if err != nil {
			t.Fatal(err)
		}
		return res, l
	}
	t.Run("confidence equal to MinSourceConfidence is offered", func(t *testing.T) {
		cfg := lawPermissive()
		cfg.MinSourceConfidence = 0.5
		if res, _ := one(t, cfg, lawFact("x", 0.5)); res.Offered != 1 || len(res.Transfers) != 1 || lawWithheldTotal(res.Withheld) != 0 {
			t.Fatalf("at the floor: %+v", res)
		}
		if res, _ := one(t, cfg, lawFact("x", math.Nextafter(0.5, 0))); res.Offered != 0 || res.Withheld.BelowSourceConfidence != 1 {
			t.Fatalf("just below the floor: %+v", res)
		}
	})
	t.Run("delivered confidence equal to MinConfidence is delivered", func(t *testing.T) {
		cfg := lawPermissive()
		cfg.DecayFactor, cfg.MinConfidence = 0.5, 0.25
		res, l := one(t, cfg, lawFact("x", 0.5)) // 0.5 * 0.5 == 0.25 exactly
		if f, ok := l.kb.Get("x"); !ok || f.Confidence != 0.25 || len(res.Transfers) != 1 {
			t.Fatalf("at the floor: %+v %+v", f, res)
		}
		res, l = one(t, cfg, lawFact("x", math.Nextafter(0.5, 0)))
		if _, ok := l.kb.Get("x"); ok || res.Dropped.BelowMinConfidence != 1 {
			t.Fatalf("just below the floor: %+v", res)
		}
	})
	t.Run("zero confidence travels when both floors are zero", func(t *testing.T) {
		res, l := one(t, lawPermissive(), lawFact("x", 0))
		if _, ok := l.kb.Get("x"); !ok || len(res.Transfers) != 1 {
			t.Fatalf("%+v", res)
		}
	})
	t.Run("MaxHops 0 is unlimited", func(t *testing.T) {
		f := lawFact("x", 1)
		f.Source, f.Prov = "relayed", knowledge.Provenance{From: "far", Hops: 1 << 30}
		res, l := one(t, lawPermissive(), f)
		if got, _ := l.kb.Get("x"); len(res.Transfers) != 1 || got.Prov.Hops != 1<<30+1 {
			t.Fatalf("%+v %+v", res, got)
		}
	})
	t.Run("MaxHops is reached but not exceeded", func(t *testing.T) {
		cfg := lawPermissive()
		cfg.MaxHops = 3
		f := lawFact("x", 1)
		f.Source, f.Prov = "relayed", knowledge.Provenance{From: "far", Hops: 2}
		res, l := one(t, cfg, f)
		if got, _ := l.kb.Get("x"); len(res.Transfers) != 1 || got.Prov.Hops != 3 {
			t.Fatalf("hops 2 -> 3 must be delivered: %+v %+v", res, got)
		}
		f.Prov.Hops = 3
		if res, _ := one(t, cfg, f); res.Withheld.MaxHops != 1 || res.Offered != 0 {
			t.Fatalf("a fact at MaxHops must be withheld: %+v", res)
		}
	})

	stats := &lawStats{}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name: "L20 hops",
		Setup: func(r *rand.Rand) *lawWorld {
			cfg := lawSpreadCfg(r)
			cfg.MaxHops = 1 + r.Intn(3)
			return newLawWorld(3+r.Intn(3), cfg, stats, nil)
		},
		Actions: lawActions(lawGen{expiry: true, relayedHops: true}, lawListeners{}, func(w *lawWorld, st lawStep) error {
			for _, c := range st.caps {
				if c.fact.Prov.Hops > w.cfg.MaxHops || c.fact.Prov.Hops < 1 {
					return fmt.Errorf("delivered %s with %d hops, MaxHops %d", c.fact.ID, c.fact.Prov.Hops, w.cfg.MaxHops)
				}
				if c.fact.Prov.Hops == w.cfg.MaxHops {
					stats.add("deliveries at exactly MaxHops", 1)
				}
			}
			return nil
		}),
	}, lawtest.WithMinSteps(1500))
	stats.need(t, "deliveries at exactly MaxHops", 100)
}

// ---------------------------------------------------------------------------
// L21 nil and storeless tellers and listeners
// ---------------------------------------------------------------------------

func TestLaw_L21_SkippedHolders(t *testing.T) {
	type events struct {
		log    []string
		clocks int
	}
	mk := func(t *testing.T, ev *events) *spread.Spreader {
		return mustSpreader(t, lawPermissive(), spread.WithHooks(spread.Hooks{
			OnSpread:     func(spread.Result, error) { ev.log = append(ev.log, "spread") },
			OnSkip:       func(reason string) { ev.log = append(ev.log, "skip:"+reason) },
			OnSpreadDone: func(time.Duration) { ev.log = append(ev.log, "done") },
		}), spread.WithClock(func() time.Time { ev.clocks++; return time.Unix(int64(ev.clocks), 0) }))
	}
	for _, tt := range []struct {
		name   string
		teller spread.Holder
		want   string
	}{
		{"nil teller", nil, "skip:nil_teller"},
		{"teller without a store", &lawHolder{id: "t"}, "skip:no_store"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var ev events
			res, err := mk(t, &ev).Spread(tt.teller, []spread.Holder{lawHolderWith("a", lawFact("x", 1)), nil}, 1)
			if err != nil || !reflect.DeepEqual(res, spread.Result{}) {
				t.Fatalf("res %+v err %v, want the zero Result and no error", res, err)
			}
			if !slices.Equal(ev.log, []string{tt.want}) || ev.clocks != 0 {
				t.Fatalf("events %v with %d clock reads, want only %q and no clock read", ev.log, ev.clocks, tt.want)
			}
		})
	}
	t.Run("listener counts", func(t *testing.T) {
		r := rand.New(rand.NewSource(21))
		for range 400 {
			teller := lawHolderWith("t", lawFact("x", 1), lawFact("y", 0.9))
			var ls []spread.Holder
			var wantNil, wantNoStore, valid int
			for range r.Intn(8) {
				switch r.Intn(6) {
				case 0:
					ls = append(ls, nil)
					wantNil++
				case 1:
					ls = append(ls, &lawHolder{id: "nostore"})
					wantNoStore++
				case 2:
					ls = append(ls, teller) // itself: silent
				case 3:
					ls = append(ls, &lawHolder{id: "t"}) // same ID, no store: still silent, checked before the store
				case 4:
					ls = append(ls, lawHolderWith("t")) // same ID, with a store: silent, receives nothing
				default:
					ls = append(ls, lawHolderWith("ok"))
					valid++
				}
			}
			var ev events
			res, err := mk(t, &ev).Spread(teller, ls, 1)
			if err != nil {
				t.Fatal(err)
			}
			if res.SkippedListeners != (spread.SkippedListeners{Nil: wantNil, NoStore: wantNoStore}) || res.Offered != 2*valid || len(res.Transfers) != 2*valid {
				t.Fatalf("listeners %s: skipped %+v offered %d transfers %d, want nil %d nostore %d offered %d", lawIDs(ls), res.SkippedListeners, res.Offered, len(res.Transfers), wantNil, wantNoStore, 2*valid)
			}
			for _, l := range ls {
				if l != nil && l.ID() == "t" && l.Knowledge() != nil && l != spread.Holder(teller) && l.Knowledge().Len() != 0 {
					t.Fatalf("a listener with the teller's ID received facts")
				}
			}
			if !slices.Equal(ev.log, []string{"spread", "done"}) || ev.clocks != 2 {
				t.Fatalf("events %v, clock reads %d", ev.log, ev.clocks)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L22 the delivered copy
// ---------------------------------------------------------------------------

func TestLaw_L22_DeliveredCopy(t *testing.T) {
	exp := knowledge.Tick(50)
	fact := knowledge.Fact{ID: "x", Type: "t", Subject: "s", Discriminator: "d", Payload: "payload", Confidence: 0.8, Source: "observed", Observed: 3, FadedAt: 7, Expiry: &exp,
		Prov: knowledge.Provenance{EventID: "ev"}}
	t.Run("fields", func(t *testing.T) {
		teller, a, b := lawHolderWith("t", fact), lawHolderWith("a"), lawHolderWith("b")
		if _, err := lawSpread(t, spread.DefaultConfig(), teller, []spread.Holder{a, b}, 20); err != nil {
			t.Fatal(err)
		}
		for _, l := range []*lawHolder{a, b} {
			g, ok := l.kb.Get("x")
			if !ok || g.Private || g.FadedAt != 0 || g.Observed != 20 || g.Expiry == nil || *g.Expiry != 50 || g.Payload != "payload" || g.Discriminator != "d" || g.Prov.EventID != "ev" {
				t.Fatalf("%s holds %+v", l.id, g)
			}
		}
		if g, _ := teller.kb.Get("x"); g.FadedAt != 7 || g.Observed != 3 || g.Source != "observed" {
			t.Fatalf("the teller's own fact changed: %+v", g)
		}
	})
	t.Run("Expiry is a copy", func(t *testing.T) {
		teller, a, b := lawHolderWith("t", fact), lawHolderWith("a"), lawHolderWith("b")
		var fromFact, fromCopy []knowledge.Tick
		sp := mustSpreader(t, spread.DefaultConfig())
		sp.Transform = func(e spread.Encounter, d knowledge.Fact) knowledge.Fact {
			fromFact, fromCopy = append(fromFact, *e.Fact.Expiry), append(fromCopy, *d.Expiry)
			*d.Expiry += 100 // scribbling on the copy, and adopting the scribbled pointer
			return d
		}
		if _, err := sp.Spread(teller, []spread.Holder{a, b}, 20); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(fromFact, []knowledge.Tick{50, 50}) || !slices.Equal(fromCopy, []knowledge.Tick{50, 50}) {
			t.Fatalf("the second delivery saw the first one's edit: Encounter.Fact expiries %v, delivered expiries %v", fromFact, fromCopy)
		}
		if g, _ := teller.kb.Get("x"); *g.Expiry != 50 {
			t.Fatalf("teller's Expiry is now %d", *g.Expiry)
		}
		if ga, _ := a.kb.Get("x"); *ga.Expiry != 150 {
			t.Fatalf("a's Expiry %d, want the transform's 150", *ga.Expiry)
		}
		if gb, _ := b.kb.Get("x"); *gb.Expiry != 150 {
			t.Fatalf("b's Expiry %d, want the transform's 150 as well", *gb.Expiry)
		}
	})
}

// ---------------------------------------------------------------------------
// L23 Transform
// ---------------------------------------------------------------------------

func TestLaw_L23_Transform(t *testing.T) {
	cfg := spread.DefaultConfig() // decay 0.8 is inexact; use powers of two below
	cfg.DecayFactor, cfg.MinConfidence, cfg.MinSourceConfidence, cfg.SkipBackToSource = 0.5, 0.2, 0, false
	t.Run("confidence results", func(t *testing.T) {
		for _, tt := range []struct {
			name             string
			tellerConf, ret  float64
			wantConf         float64
			delivered        bool
			wantNaN, wantMin int
		}{
			{"unchanged", 0.8, 0.4, 0.4, true, 0, 0},
			{"NaN drops into TransformDropped", 0.8, math.NaN(), 0, false, 1, 0},
			{"+Inf is clamped", 0.8, math.Inf(1), 1, true, 0, 0},
			{"above 1 is clamped", 0.8, 2, 1, true, 0, 0},
			{"just above 1 is clamped", 0.8, math.Nextafter(1, 2), 1, true, 0, 0},
			{"-Inf is below the floor", 0.8, math.Inf(-1), 0, false, 0, 1},
			{"negative is below the floor", 0.8, -1, 0, false, 0, 1},
			{"just under MinConfidence", 0.8, math.Nextafter(0.2, 0), 0, false, 0, 1},
			{"exactly MinConfidence", 0.8, 0.2, 0.2, true, 0, 0},
			{"raised from under the floor into delivery", 0.2, 0.9, 0.9, true, 0, 0}, // 0.2*0.5 = 0.1 < 0.2 without the transform
			{"lowered under the floor", 1, 0.1, 0, false, 0, 1},
		} {
			t.Run(tt.name, func(t *testing.T) {
				teller, l := lawHolderWith("t", lawFact("x", tt.tellerConf)), lawHolderWith("l")
				sp := mustSpreader(t, cfg)
				sp.Transform = func(_ spread.Encounter, d knowledge.Fact) knowledge.Fact { d.Confidence = tt.ret; return d }
				res, err := sp.Spread(teller, []spread.Holder{l}, 1)
				if err != nil {
					t.Fatal(err)
				}
				g, held := l.kb.Get("x")
				if held != tt.delivered || res.Dropped.TransformDropped != tt.wantNaN || res.Dropped.BelowMinConfidence != tt.wantMin || res.Offered != 1 {
					t.Fatalf("held=%v dropped=%+v offered=%d", held, res.Dropped, res.Offered)
				}
				if tt.delivered && (g.Confidence != tt.wantConf || len(res.Transfers) != 1 || res.Transfers[0].Confidence != tt.wantConf) {
					t.Fatalf("stored %v, transfers %+v, want %v", g.Confidence, res.Transfers, tt.wantConf)
				}
			})
		}
	})
	t.Run("only Confidence, Payload and Expiry are adopted", func(t *testing.T) {
		newExp := knowledge.Tick(99)
		for _, clear := range []bool{false, true} { // adopting a nil Expiry is allowed too
			teller := lawHolderWith("t", knowledge.Fact{ID: "x", Type: "t", Subject: "s", Discriminator: "d", Confidence: 0.8, Source: "observed", Observed: 1, FadedAt: 4, Payload: "old",
				Prov: knowledge.Provenance{EventID: "ev"}})
			l := lawHolderWith("l")
			sp := mustSpreader(t, cfg)
			sp.Transform = func(e spread.Encounter, d knowledge.Fact) knowledge.Fact {
				if d.ID != "x" || d.Source != "relayed" || d.Prov.From != "t" || d.Prov.Hops != 1 || d.Observed != 7 || d.Confidence != 0.4 || e.Fact.Confidence != 0.8 || e.Now != 7 || e.Teller.ID() != "t" || e.Listener.ID() != "l" {
					t.Errorf("transform saw %+v in %+v", d, e)
				}
				exp := newExp
				if clear {
					exp = 0
				}
				out := knowledge.Fact{ID: "other", Type: "ot", Subject: "os", Discriminator: "od", Payload: "new", Confidence: 0.5, Source: "observed",
					Prov: knowledge.Provenance{From: "liar", Hops: 9, EventID: "evil", Premises: []string{"q"}}, Observed: 1000, FadedAt: 55, Private: true}
				if !clear {
					out.Expiry = &exp
				}
				return out
			}
			if _, err := sp.Spread(teller, []spread.Holder{l}, 7); err != nil {
				t.Fatal(err)
			}
			g, ok := l.kb.Get("x")
			if !ok || l.kb.Len() != 1 {
				t.Fatalf("the fact must keep its ID and nothing else may appear; store %+v", l.kb.All())
			}
			want := knowledge.Fact{ID: "x", Type: "t", Subject: "s", Discriminator: "d", Payload: "new", Confidence: 0.5, Source: "relayed",
				Prov: knowledge.Provenance{From: "t", Hops: 1, EventID: "ev"}, Observed: 7}
			if !clear {
				want.Expiry = &newExp
			}
			if !reflect.DeepEqual(g, want) {
				t.Fatalf("clear=%v stored %+v, want %+v", clear, g, want)
			}
		}
	})
	t.Run("a nil Transform is the identity", func(t *testing.T) {
		run := func(set func(*spread.Spreader)) spread.Result {
			teller, l := lawHolderWith("t", lawFact("x", 0.8)), lawHolderWith("l")
			sp := mustSpreader(t, cfg)
			set(sp)
			res, err := sp.Spread(teller, []spread.Holder{l}, 1)
			if err != nil {
				t.Fatal(err)
			}
			if g, _ := l.kb.Get("x"); g.Confidence != 0.4 {
				t.Fatalf("delivered %v, want 0.4", g.Confidence)
			}
			return res
		}
		unset := run(func(*spread.Spreader) {})
		reset := run(func(sp *spread.Spreader) { sp.Transform = lawLowerTransform; sp.Transform = nil })
		if !reflect.DeepEqual(unset, reset) {
			t.Fatalf("%+v vs %+v", unset, reset)
		}
	})

	t.Run("runs only after every filter passed, in order", func(t *testing.T) {
		stats := &lawStats{}
		var log []string
		pair := func(e spread.Encounter) string { return e.Listener.ID() + "/" + e.Fact.ID }
		p1 := func(e spread.Encounter) bool { return lawHash("a", e.Listener.ID(), e.Fact.ID)%3 != 0 }
		p2 := func(e spread.Encounter) bool { return lawHash("b", e.Listener.ID(), e.Fact.ID)%3 != 0 }
		lawtest.Run(t, lawtest.Law[*lawWorld]{
			Name: "L23 filters before transform",
			Setup: func(r *rand.Rand) *lawWorld {
				w := newLawWorld(3+r.Intn(3), lawSpreadCfg(r), stats, []spread.Option{
					spread.WithFilter(func(e spread.Encounter) bool { log = append(log, "f1:"+pair(e)); return p1(e) }),
					spread.WithFilter(func(e spread.Encounter) bool { log = append(log, "f2:"+pair(e)); return p2(e) }),
				})
				w.sp.Transform = func(e spread.Encounter, d knowledge.Fact) knowledge.Fact { log = append(log, "t:"+pair(e)); return d }
				return w
			},
			Actions: lawActions(lawGen{expiry: true, relayedHops: true}, lawListeners{withNil: true}, func(w *lawWorld, st lawStep) error {
				var want []string
				transforms := 0
				for _, s := range w.rec.seen { // every pair that reached the filters, in order
					e := spread.Encounter{Listener: &lawHolder{id: s.listener}, Fact: knowledge.Fact{ID: s.fact}}
					want = append(want, "f1:"+s.listener+"/"+s.fact)
					if p1(e) {
						want = append(want, "f2:"+s.listener+"/"+s.fact)
						if p2(e) {
							want = append(want, "t:"+s.listener+"/"+s.fact)
							transforms++
						}
					}
				}
				got := log
				log = nil
				if !slices.Equal(got, want) {
					return fmt.Errorf("call log %v, want %v", got, want)
				}
				stats.add("transforms", transforms)
				return nil
			}),
		}, lawtest.WithMinSteps(1500))
		stats.need(t, "transforms", 200)
	})
}

// ---------------------------------------------------------------------------
// L24 Each on Dropped, Withheld and SkippedListeners
// ---------------------------------------------------------------------------

func TestLaw_L24_EachVisitsEveryReason(t *testing.T) {
	type visit struct {
		reason string
		n      int
	}
	collect := func(each func(func(string, int))) (v []visit) {
		each(func(r string, n int) { v = append(v, visit{r, n}) })
		return v
	}
	t.Run("fixed order, distinct counts", func(t *testing.T) {
		if got, want := collect(spread.Dropped{Filtered: 1, BackToSource: 2, BelowMinConfidence: 3, TransformDropped: 4}.Each),
			[]visit{{"filtered", 1}, {"back_to_source", 2}, {"below_min_confidence", 3}, {"transform_dropped", 4}}; !slices.Equal(got, want) {
			t.Fatalf("Dropped.Each = %v, want %v", got, want)
		}
		if got, want := collect(spread.Withheld{Expired: 1, BelowSourceConfidence: 2, Private: 3, MaxHops: 4}.Each),
			[]visit{{"private", 3}, {"max_hops", 4}, {"below_source_confidence", 2}, {"expired", 1}}; !slices.Equal(got, want) {
			t.Fatalf("Withheld.Each = %v, want %v", got, want)
		}
		if got, want := collect(spread.SkippedListeners{Nil: 1, NoStore: 2}.Each), []visit{{"nil_listener", 1}, {"no_store", 2}}; !slices.Equal(got, want) {
			t.Fatalf("SkippedListeners.Each = %v, want %v", got, want)
		}
	})
	t.Run("zeros included and every field covered", func(t *testing.T) {
		r := rand.New(rand.NewSource(24))
		each := map[string]func(reflect.Value) func(func(string, int)){
			"Dropped":          func(v reflect.Value) func(func(string, int)) { return v.Interface().(spread.Dropped).Each },
			"Withheld":         func(v reflect.Value) func(func(string, int)) { return v.Interface().(spread.Withheld).Each },
			"SkippedListeners": func(v reflect.Value) func(func(string, int)) { return v.Interface().(spread.SkippedListeners).Each },
		}
		for name, typ := range map[string]reflect.Type{"Dropped": reflect.TypeOf(spread.Dropped{}), "Withheld": reflect.TypeOf(spread.Withheld{}), "SkippedListeners": reflect.TypeOf(spread.SkippedListeners{})} {
			for range 200 {
				v := reflect.New(typ).Elem()
				total := 0
				for i := range v.NumField() {
					n := 0
					if r.Intn(2) == 0 {
						n = r.Intn(50)
					}
					v.Field(i).SetInt(int64(n))
					total += n
				}
				visits := collect(each[name](v))
				if len(visits) != typ.NumField() {
					t.Fatalf("%s.Each visited %d reasons, the struct has %d counters", name, len(visits), typ.NumField())
				}
				sum := 0
				seen := map[string]bool{}
				for _, vis := range visits {
					sum += vis.n
					if vis.reason == "" || seen[vis.reason] {
						t.Fatalf("%s.Each reason %q is empty or repeated", name, vis.reason)
					}
					seen[vis.reason] = true
				}
				if sum != total {
					t.Fatalf("%s.Each counts sum to %d, the struct holds %d", name, sum, total)
				}
				if again := collect(each[name](v)); !slices.Equal(visits, again) {
					t.Fatalf("%s.Each order is not fixed: %v then %v", name, visits, again)
				}
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L25 Typed and TypedTransform
// ---------------------------------------------------------------------------

func TestLaw_L25_TypedFailsClosed(t *testing.T) {
	t.Run("direct calls", func(t *testing.T) {
		a, b := lawHolderWith("a"), &lawOther{*lawHolderWith("b")}
		e := func(teller, listener spread.Holder) spread.Encounter {
			return spread.Encounter{Teller: teller, Listener: listener, Fact: lawFact("x", 0.5), Now: 3}
		}
		for _, tt := range []struct {
			name         string
			enc          spread.Encounter
			wantCalled   bool
			wantMismatch int
		}{
			{"both expected", e(a, a), true, 0},
			{"teller nil", e(nil, a), false, 1},
			{"listener nil", e(a, nil), false, 1},
			{"both nil", e(nil, nil), false, 1}, // one mismatch per encounter: the first failure blocks
			{"teller wrong type", e(b, a), false, 1},
			{"listener wrong type", e(a, b), false, 1},
		} {
			t.Run(tt.name, func(t *testing.T) {
				var log []string
				called := 0
				cond := spread.Typed(func(te spread.TypedEncounter[*lawHolder]) bool {
					called++
					if te.Fact.ID != "x" || te.Now != 3 || te.Teller != a || te.Listener != a {
						t.Errorf("TypedEncounter %+v does not mirror the Encounter", te)
					}
					return true
				}, spread.OnMismatch(func(got spread.Encounter) {
					log = append(log, "first")
					if got.Fact.ID != "x" || got.Now != 3 {
						t.Errorf("OnMismatch got %+v", got)
					}
				}), spread.OnMismatch(nil), spread.OnMismatch(func(spread.Encounter) { log = append(log, "second") }))
				ok := cond(tt.enc)
				log = append(log, "returned")
				if ok != tt.wantCalled || (called == 1) != tt.wantCalled || (called > 1) {
					t.Fatalf("filter result %v, f called %d times", ok, called)
				}
				want := []string{"returned"}
				if tt.wantMismatch > 0 {
					want = []string{"first", "second", "returned"} // callbacks run in order, before the block is reported
				}
				if !slices.Equal(log, want) {
					t.Fatalf("log %v, want %v", log, want)
				}
			})
		}
		if spread.Typed[*lawHolder](nil) != nil || spread.TypedTransform[*lawHolder](nil) != nil {
			t.Fatal("a nil f must give a nil condition and a nil transform")
		}
		if sp := mustSpreader(t, spread.DefaultConfig(), spread.WithFilter(spread.Typed[*lawHolder](nil))); sp == nil {
			t.Fatal("WithFilter must ignore the nil condition")
		}
	})
	t.Run("interface H accepts every non-nil holder", func(t *testing.T) {
		calls := 0
		cond := spread.Typed(func(spread.TypedEncounter[spread.Holder]) bool { calls++; return true })
		a, b := lawHolderWith("a"), &lawOther{*lawHolderWith("b")}
		if !cond(spread.Encounter{Teller: a, Listener: b}) || calls != 1 || cond(spread.Encounter{Teller: nil, Listener: b}) || calls != 1 {
			t.Fatalf("calls=%d", calls)
		}
	})
	t.Run("transform passes a mismatch through unchanged", func(t *testing.T) {
		a, b := lawHolderWith("a"), &lawOther{*lawHolderWith("b")}
		mismatches, called := 0, 0
		tf := spread.TypedTransform(func(_ spread.TypedEncounter[*lawHolder], d knowledge.Fact) knowledge.Fact {
			called++
			d.Confidence = 0.01
			return d
		}, spread.OnMismatch(func(spread.Encounter) { mismatches++ }))
		in := lawFact("x", 0.5)
		for _, enc := range []spread.Encounter{{Teller: b, Listener: a}, {Teller: a, Listener: b}, {Teller: nil, Listener: a}, {Teller: a, Listener: nil}} {
			if out := tf(enc, in); !reflect.DeepEqual(out, in) {
				t.Fatalf("a mismatch changed the delivery: %+v", out)
			}
		}
		if called != 0 || mismatches != 4 {
			t.Fatalf("f called %d times, OnMismatch %d times", called, mismatches)
		}
		if out := tf(spread.Encounter{Teller: a, Listener: a}, in); out.Confidence != 0.01 || called != 1 {
			t.Fatalf("matching holders must reach f: %+v", out)
		}
	})

	// HolderMismatches equals the OnMismatch call count, and a mismatched filter
	// is also a Dropped.Filtered, over random mixtures of holder types.
	r := rand.New(rand.NewSource(25))
	checked := 0
	for range 400 {
		nf := 1 + r.Intn(3)
		var facts []knowledge.Fact
		for i := range nf {
			facts = append(facts, lawFact(fmt.Sprint("f", i), 0.5))
		}
		mkHolder := func(id string, typed bool) (spread.Holder, bool) {
			h := lawHolderWith(id)
			if typed {
				return h, true
			}
			return &lawOther{*h}, false
		}
		tellerAny, tellerOK := mkHolder("t", lawtest.Chance(r, 0.6))
		for _, f := range facts {
			if _, err := tellerAny.Knowledge().Add(f); err != nil {
				t.Fatal(err)
			}
		}
		var ls []spread.Holder
		matched, pairs := 0, 0
		for i := range r.Intn(5) {
			l, ok := mkHolder(fmt.Sprint("l", i), lawtest.Chance(r, 0.6))
			ls = append(ls, l)
			pairs += nf
			if ok && tellerOK {
				matched += nf
			}
		}
		for _, asTransform := range []bool{false, true} {
			cb := 0
			opt := spread.OnMismatch(func(spread.Encounter) { cb++ })
			calls := 0
			var sp *spread.Spreader
			if asTransform {
				sp = mustSpreader(t, lawPermissive())
				sp.Transform = spread.TypedTransform(func(_ spread.TypedEncounter[*lawHolder], d knowledge.Fact) knowledge.Fact {
					calls++
					d.Confidence = 0.25
					return d
				}, opt)
			} else {
				sp = mustSpreader(t, lawPermissive(), spread.WithFilter(spread.Typed(func(spread.TypedEncounter[*lawHolder]) bool { calls++; return true }, opt)))
			}
			// fresh listener stores for each variant
			fresh := make([]spread.Holder, len(ls))
			for i, l := range ls {
				h := lawHolderWith(l.ID())
				if _, ok := l.(*lawHolder); ok {
					fresh[i] = h
				} else {
					fresh[i] = &lawOther{*h}
				}
			}
			res, err := sp.Spread(tellerAny, fresh, 1)
			if err != nil {
				t.Fatal(err)
			}
			if res.HolderMismatches != cb || res.HolderMismatches != pairs-matched || calls != matched {
				t.Fatalf("transform=%v: HolderMismatches %d, callbacks %d, f calls %d; want %d mismatches and %d calls", asTransform, res.HolderMismatches, cb, calls, pairs-matched, matched)
			}
			if asTransform {
				if res.Dropped.Filtered != 0 || len(res.Transfers) != pairs {
					t.Fatalf("a mismatched transform must deliver: %+v", res)
				}
				for i, tr := range res.Transfers {
					if wantHalf := (i/nf < len(ls)) && tellerOK && isTyped(ls[i/nf]); (tr.Confidence == 0.25) != wantHalf {
						t.Fatalf("transfer %+v: transformed=%v, want %v", tr, tr.Confidence == 0.25, wantHalf)
					}
				}
			} else if res.Dropped.Filtered != pairs-matched || len(res.Transfers) != matched {
				t.Fatalf("a mismatched filter must block: %+v (pairs %d matched %d)", res, pairs, matched)
			}
			checked += pairs - matched
		}
	}
	if checked < 300 {
		t.Fatalf("only %d mismatches exercised", checked)
	}
}

func isTyped(h spread.Holder) bool { _, ok := h.(*lawHolder); return ok }

// ---------------------------------------------------------------------------
// L26 store errors
// ---------------------------------------------------------------------------

func TestLaw_L26_StoreErrors(t *testing.T) {
	r := rand.New(rand.NewSource(26))
	sawErrors := 0
	for range 300 {
		nf := 1 + r.Intn(3)
		var facts []knowledge.Fact
		for i := range nf {
			facts = append(facts, lawFact(fmt.Sprint("f", i), 0.5))
		}
		teller := lawHolderWith("t", facts...)
		var ls []spread.Holder
		var want []string // expected error prefixes, in order
		wantTransfers := 0
		conflicts := map[string][]string{}
		for i := range 1 + r.Intn(4) {
			id := fmt.Sprint("l", i)
			var held []knowledge.Fact
			for _, f := range facts {
				if lawtest.Chance(r, 0.4) {
					held = append(held, knowledge.Fact{ID: f.ID, Type: f.Type + "-other", Subject: f.Subject, Confidence: 1, Source: "observed"})
					conflicts[id] = append(conflicts[id], f.ID)
					want = append(want, "spread: t -> "+id+": ")
				} else {
					wantTransfers++
				}
			}
			ls = append(ls, lawHolderWith(id, held...))
		}
		var seen error
		res, err := lawSpread(t, lawPermissive(), teller, ls, 1, spread.WithHooks(spread.Hooks{OnSpread: func(_ spread.Result, e error) { seen = e }}))
		if len(want) == 0 {
			if err != nil || seen != nil {
				t.Fatalf("no conflicts but error %v / %v", err, seen)
			}
		} else {
			sawErrors += len(want)
			if !errors.Is(err, knowledge.ErrIdentityMismatch) || lawErrCount(err) != len(want) || seen == nil || seen.Error() != err.Error() {
				t.Fatalf("error %v (%d joined), hook saw %v; want %d identity mismatches", err, lawErrCount(err), seen, len(want))
			}
			for i, e := range err.(interface{ Unwrap() []error }).Unwrap() {
				if !strings.HasPrefix(e.Error(), want[i]) || !errors.Is(e, knowledge.ErrIdentityMismatch) {
					t.Fatalf("error %d is %q, want prefix %q and a wrapped ErrIdentityMismatch", i, e, want[i])
				}
			}
		}
		if len(res.Transfers) != wantTransfers || res.Offered != wantTransfers+len(want) {
			t.Fatalf("transfers %d offered %d, want %d and %d (deliveries around a failure must stay)", len(res.Transfers), res.Offered, wantTransfers, wantTransfers+len(want))
		}
		for _, l := range ls {
			for _, f := range facts {
				g, ok := l.Knowledge().Get(f.ID)
				if !ok {
					t.Fatalf("%s lacks %s", l.ID(), f.ID)
				}
				if bad := slices.Contains(conflicts[l.ID()], f.ID); bad != (g.Type == f.Type+"-other") {
					t.Fatalf("%s holds %+v for %s; conflict=%v", l.ID(), g, f.ID, bad)
				}
			}
		}
	}
	if sawErrors < 200 {
		t.Fatalf("only %d store errors exercised", sawErrors)
	}
}

// ---------------------------------------------------------------------------
// L27 WithHooks chains in order
// ---------------------------------------------------------------------------

func TestLaw_L27_HooksChain(t *testing.T) {
	r := rand.New(rand.NewSource(27))
	runs := 0
	for range 500 {
		var log []string
		var opts []spread.Option
		type plan struct{ spread, skip, done bool }
		var plans []plan
		for i := range r.Intn(5) {
			p := plan{lawtest.Chance(r, 0.6), lawtest.Chance(r, 0.6), lawtest.Chance(r, 0.6)}
			plans = append(plans, p)
			tag := fmt.Sprint("h", i)
			var h spread.Hooks
			if p.spread {
				h.OnSpread = func(spread.Result, error) { log = append(log, tag+".spread") }
			}
			if p.skip {
				h.OnSkip = func(string) { log = append(log, tag+".skip") }
			}
			if p.done {
				h.OnSpreadDone = func(time.Duration) { log = append(log, tag+".done") }
			}
			opts = append(opts, spread.WithHooks(h))
		}
		withClock := lawtest.Chance(r, 0.7)
		reads, script := 0, []int64{lawtest.Pick(r, []int64{0, 4, 9}), lawtest.Pick(r, []int64{1, 4, 8})}
		if withClock {
			opts = append(opts, spread.WithClock(func() time.Time { v := script[min(reads, 1)]; reads++; return time.Unix(v, 0) }))
			if lawtest.Chance(r, 0.5) {
				opts = append(opts, spread.WithClock(nil)) // ignored: the first clock stays
			}
		}
		var done []time.Duration
		opts = append(opts, spread.WithHooks(spread.Hooks{OnSpreadDone: func(d time.Duration) { done = append(done, d) }}))
		teller, l := lawHolderWith("t", lawFact("x", 1)), lawHolderWith("l")
		var hookRes spread.Result
		opts = append(opts, spread.WithHooks(spread.Hooks{OnSpread: func(res spread.Result, _ error) {
			hookRes = res
			if l.kb.Len() != 1 {
				t.Errorf("OnSpread ran before the delivery was made")
			}
		}}))
		sp := mustSpreader(t, lawPermissive(), opts...)

		var want []string
		if lawtest.Chance(r, 0.3) { // the skip path
			log = nil
			if _, err := sp.Spread(nil, nil, 1); err != nil {
				t.Fatal(err)
			}
			for i, p := range plans {
				if p.skip {
					want = append(want, fmt.Sprintf("h%d.skip", i))
				}
			}
			if !slices.Equal(log, want) || reads != 0 || len(done) != 0 {
				t.Fatalf("skip path: log %v (want %v), clock reads %d, done %v", log, want, reads, done)
			}
			continue
		}
		res, err := sp.Spread(teller, []spread.Holder{l}, 1)
		if err != nil {
			t.Fatal(err)
		}
		runs++
		for i, p := range plans {
			if p.spread {
				want = append(want, fmt.Sprintf("h%d.spread", i))
			}
		}
		if withClock {
			for i, p := range plans {
				if p.done {
					want = append(want, fmt.Sprintf("h%d.done", i))
				}
			}
		}
		if !slices.Equal(log, want) {
			t.Fatalf("log %v, want %v (OnSpread hooks first in order given, then OnSpreadDone hooks)", log, want)
		}
		if !reflect.DeepEqual(hookRes, res) {
			t.Fatalf("hook saw %+v, Spread returned %+v", hookRes, res)
		}
		if withClock {
			if wantD := max(time.Duration(script[1]-script[0])*time.Second, 0); reads != 2 || !slices.Equal(done, []time.Duration{wantD}) {
				t.Fatalf("clock read %d times, OnSpreadDone saw %v, want once with %v", reads, done, wantD)
			}
		} else if reads != 0 || len(done) != 0 {
			t.Fatalf("no clock: OnSpreadDone %v, reads %d", done, reads)
		}
	}
	if runs < 200 {
		t.Fatalf("only %d full Spread runs", runs)
	}
}

// L28 a first-hand fact has no Prov.From, so the echo guard must not match a
// listener whose ID is empty: that listener is told it.
func TestLaw_L28_EmptyFromNeverEchoSuppressed(t *testing.T) {
	cfg := lawPermissive()
	cfg.SkipBackToSource = true
	teller := lawHolderWith("t", lawFact("a", 0.9))
	l := lawHolderWith("")
	res, err := lawSpread(t, cfg, teller, []spread.Holder{l}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if res.Dropped.BackToSource != 0 || len(res.Transfers) != 1 || len(l.kb.All()) != 1 {
		t.Fatalf("empty-ID listener: dropped %+v, transfers %d, stored %d; want one delivery", res.Dropped, len(res.Transfers), len(l.kb.All()))
	}
}
