package knowledge

// Law tests for the knowledge package. Each test is named TestLaw_<ID>_<Name>;
// the IDs (H = high level behaviour, L = lower level implementation) match the
// law list kept with the spec. Sequence laws use internal/lawtest.

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"math/big"
	"math/rand"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Whealinghold/rumour_mill/internal/lawtest"
)

// ---------------------------------------------------------------- generators

var (
	lawTypes    = []string{"notice", "Notice", "bell"}
	lawSubjects = []string{"", "well", "Well", "gate"}
	lawDiscs    = []string{"", "d1"}
	lawSources  = []string{"observed", "relayed", "hearsay", "derived", "stranger", "Observed"}
)

func lawRanks() map[string]int {
	return map[string]int{"observed": 3, "relayed": 2, "hearsay": 2, "derived": 1}
}

// lawConfidence draws from values that hit ties, clamps and infinities, or a uniform value.
func lawConfidence(r *rand.Rand) float64 {
	special := []float64{-1, 0, 0.2, 0.2, 0.5, 0.5, 0.75, 1, 1.5, math.Inf(1), math.Inf(-1), math.SmallestNonzeroFloat64}
	if lawtest.Chance(r, 0.7) {
		return lawtest.Pick(r, special)
	}
	return r.Float64()
}

// lawFact returns a valid fact with a derived ID drawn from a small identity pool,
// so duplicates (merges) are frequent. Confidence is never NaN.
func lawFact(r *rand.Rand) Fact {
	f := Fact{
		Type:          lawtest.Pick(r, lawTypes),
		Subject:       lawtest.Pick(r, lawSubjects),
		Discriminator: lawtest.Pick(r, lawDiscs),
		Confidence:    lawConfidence(r),
		Source:        lawtest.Pick(r, lawSources),
		Observed:      Tick(r.Intn(10)),
		Private:       r.Intn(2) == 0,
		Payload:       r.Intn(3),
	}
	if lawtest.Chance(r, 0.3) {
		f.Prov = Provenance{From: "p", Hops: r.Intn(3), EventID: "e", Premises: []string{"x", "y"}[:r.Intn(3)]}
	}
	if lawtest.Chance(r, 0.4) {
		e := Tick(r.Intn(16) - 3)
		f.Expiry = &e
	}
	if lawtest.Chance(r, 0.2) {
		f.FadedAt = Tick(r.Intn(10))
	}
	return f
}

// lawLiveFact is lawFact without an Expiry. The rank and confidence laws
// (H3, H4) are about the merge policy; a lapsed stored copy is replaced
// whatever the policy says (spec 3.1 step 5), which those laws do not model.
func lawLiveFact(r *rand.Rand) Fact {
	f := lawFact(r)
	f.Expiry = nil
	return f
}

// lawConfig returns a random valid config over the law source vocabulary.
func lawConfig(r *rand.Rand) Config {
	c := DefaultConfig()
	c.SourceRanks = lawRanks()
	c.UnrankedRank = r.Intn(3)
	if lawtest.Chance(r, 0.4) {
		c.SourceRanks["derived"] = 0 // an explicit zero rank must beat UnrankedRank
	}
	c.QueryFloor = lawtest.Pick(r, []float64{0, 0.2, 0.5, 1})
	if lawtest.Chance(r, 0.5) {
		c.MaxFacts = 1 + r.Intn(6)
	}
	if lawtest.Chance(r, 0.6) {
		c.Fade.DefaultHalfLife = int64(1 + r.Intn(8))
	}
	if lawtest.Chance(r, 0.5) {
		c.Fade.HalfLives = map[string]int64{"observed": int64(r.Intn(6)), "relayed": 3}
	}
	c.Fade.ForgetBelow = lawtest.Pick(r, []float64{0, 0, 0.1, 0.3})
	return c
}

func lawCloneCfg(c Config) Config {
	c.SourceRanks = maps.Clone(c.SourceRanks)
	c.Fade.HalfLives = maps.Clone(c.Fade.HalfLives)
	return c
}

func lawID(f Fact) string { return f.Type + "\x1f" + f.Subject + "\x1f" + f.Discriminator }

func lawRank(cfg Config, src string) int {
	if r, ok := cfg.SourceRanks[src]; ok {
		return r
	}
	return cfg.UnrankedRank
}

func lawClamp(c float64) float64 { return min(max(c, 0), 1) }

func lawExpired(f Fact, now Tick) bool { return f.Expiry != nil && *f.Expiry <= now }

func lawDesc(f Fact) string {
	exp := "nil"
	if f.Expiry != nil {
		exp = fmt.Sprint(*f.Expiry)
	}
	return fmt.Sprintf("{ID:%q T:%q S:%q D:%q src:%q c:%v obs:%d fadedAt:%d exp:%s prem:%v}",
		f.ID, f.Type, f.Subject, f.Discriminator, f.Source, f.Confidence, f.Observed, f.FadedAt, exp, f.Prov.Premises)
}

// lawSame compares facts bit-exactly on confidence (so NaN equals NaN) and deeply elsewhere.
func lawSame(a, b Fact) bool {
	if math.Float64bits(a.Confidence) != math.Float64bits(b.Confidence) {
		return false
	}
	a.Confidence, b.Confidence = 0, 0
	return reflect.DeepEqual(a, b)
}

func lawSameFacts(a, b []Fact) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !lawSame(a[i], b[i]) {
			return false
		}
	}
	return true
}

func lawCopyFact(f Fact) Fact {
	if f.Prov.Premises != nil {
		f.Prov.Premises = append([]string{}, f.Prov.Premises...)
	}
	if f.Expiry != nil {
		e := *f.Expiry
		f.Expiry = &e
	}
	return f
}

func lawCopyFacts(fs []Fact) []Fact {
	out := make([]Fact, len(fs))
	for i, f := range fs {
		out[i] = lawCopyFact(f)
	}
	return out
}

func lawIDs(fs []Fact) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = f.ID
	}
	return out
}

func lawByID(fs []Fact) map[string]Fact {
	m := make(map[string]Fact, len(fs))
	for _, f := range fs {
		m[f.ID] = f
	}
	return m
}

func lawWants(got, want []Fact, what string) error {
	if !lawSameFacts(got, want) {
		return fmt.Errorf("%s changed: got %d facts, want %d\n got:  %v\n want: %v", what, len(got), len(want), lawDescs(got), lawDescs(want))
	}
	return nil
}

func lawDescs(fs []Fact) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = lawDesc(f)
	}
	return out
}

func lawEmptyEq(a, b []string) bool { return len(a) == 0 && len(b) == 0 || slices.Equal(a, b) }

// lawQuery draws a query (and a now tick) that hits floor and expiry boundaries.
func lawQuery(r *rand.Rand, facts []Fact) (Query, Tick) {
	var q Query
	if lawtest.Chance(r, 0.4) {
		q.Type = lawtest.Pick(r, append([]string{"NOTICE"}, lawTypes...))
	}
	if lawtest.Chance(r, 0.4) {
		q.Subject = lawtest.Pick(r, append([]string{"WELL"}, lawSubjects...))
	}
	if lawtest.Chance(r, 0.4) {
		for n := 1 + r.Intn(3); n > 0; n-- {
			q.Sources = append(q.Sources, lawtest.Pick(r, lawSources))
		}
	}
	if lawtest.Chance(r, 0.6) {
		var v float64
		if len(facts) > 0 && lawtest.Chance(r, 0.5) {
			v = lawtest.Pick(r, facts).Confidence
		} else {
			v = lawtest.Pick(r, []float64{0, 0.2, 0.5, 1, 1.5, -1, math.NaN(), math.Inf(1), math.Inf(-1)})
		}
		q.MinConfidence = &v
	}
	now := Tick(r.Intn(20) - 3)
	if lawtest.Chance(r, 0.5) {
		var exps []Tick
		for _, f := range facts {
			if f.Expiry != nil {
				exps = append(exps, *f.Expiry)
			}
		}
		if len(exps) > 0 {
			now = lawtest.Pick(r, exps)
		}
	}
	return q, now
}

// lawWildFader returns hostile results (NaN, infinities, out of range) keyed on
// its inputs, so the store's own guarding is what keeps confidence sane.
func lawWildFader(f Fact, now, _ Tick) (float64, bool) {
	vals := []float64{math.NaN(), math.Inf(1), math.Inf(-1), 7, -3, 0.5, 1, 0, math.MaxFloat64, -math.MaxFloat64}
	i := (len(f.ID) + int(now&0xff) + int(f.Confidence*10)) % len(vals)
	return vals[i], i%5 == 0
}

// lawSt is the state of the general chaos laws: one store and its config.
type lawSt struct {
	s   *Store
	cfg Config
}

func lawNewSt(t *testing.T, r *rand.Rand, wild bool) *lawSt {
	cfg := lawConfig(r)
	var opts []Option
	if wild {
		opts = append(opts, WithFader(lawWildFader))
	}
	return &lawSt{s: mustStore(t, cfg, opts...), cfg: cfg}
}

func lawAddOK(s *Store, f Fact) (AddResult, error) {
	res, err := s.Add(f)
	if err != nil && !errors.Is(err, ErrInvalidFact) && !errors.Is(err, ErrIdentityMismatch) {
		return res, fmt.Errorf("Add returned an unclassified error: %w", err)
	}
	return res, nil
}

// lawChaosActions mixes valid adds, invalid adds, fades and prunes.
func lawChaosActions() []lawtest.Action[*lawSt] {
	return []lawtest.Action[*lawSt]{
		{Name: "add", Weight: 6, Run: func(st *lawSt, r *rand.Rand) (string, error) {
			f := lawFact(r)
			if lawtest.Chance(r, 0.1) {
				f.ID = lawtest.Pick(r, []string{"k1", "k2", "k3"})
			}
			if lawtest.Chance(r, 0.05) {
				f.Confidence = math.NaN()
			}
			if lawtest.Chance(r, 0.03) {
				f.Type = ""
			}
			_, err := lawAddOK(st.s, f)
			return "Add" + lawDesc(f), err
		}},
		{Name: "fade", Weight: 2, Run: func(st *lawSt, r *rand.Rand) (string, error) {
			now := Tick(r.Intn(25))
			st.s.Fade(now)
			return fmt.Sprintf("Fade(%d)", now), nil
		}},
		{Name: "prune", Weight: 1, Run: func(st *lawSt, r *rand.Rand) (string, error) {
			now := Tick(r.Intn(20) - 3)
			st.s.Prune(now)
			return fmt.Sprintf("Prune(%d)", now), nil
		}},
	}
}

// ---------------------------------------------------------------------- H1, H2

func TestLaw_H1_ConfidenceBounded(t *testing.T) {
	for _, wild := range []bool{false, true} {
		t.Run(fmt.Sprintf("wildFader=%v", wild), func(t *testing.T) {
			lawtest.Run(t, lawtest.Law[*lawSt]{
				Name:    "H1 every stored confidence is in [0,1]",
				Setup:   func(r *rand.Rand) *lawSt { return lawNewSt(t, r, wild) },
				Actions: lawChaosActions(),
				Invariants: []func(*lawSt) error{func(st *lawSt) error {
					for _, f := range st.s.All() {
						if !(f.Confidence >= 0 && f.Confidence <= 1) {
							return fmt.Errorf("fact %s has confidence %v", lawDesc(f), f.Confidence)
						}
					}
					return nil
				}},
			}, lawtest.WithMinSteps(1000))
		})
	}
}

func TestLaw_H2_LenNeverExceedsMaxFacts(t *testing.T) {
	for _, wild := range []bool{false, true} {
		t.Run(fmt.Sprintf("wildFader=%v", wild), func(t *testing.T) {
			lawtest.Run(t, lawtest.Law[*lawSt]{
				Name:    "H2 Len <= MaxFacts when MaxFacts > 0",
				Setup:   func(r *rand.Rand) *lawSt { return lawNewSt(t, r, wild) },
				Actions: lawChaosActions(),
				Invariants: []func(*lawSt) error{func(st *lawSt) error {
					if n := st.s.Len(); st.cfg.MaxFacts > 0 && n > st.cfg.MaxFacts {
						return fmt.Errorf("Len %d exceeds MaxFacts %d", n, st.cfg.MaxFacts)
					}
					if st.s.Len() != len(st.s.All()) {
						return fmt.Errorf("Len %d != len(All) %d", st.s.Len(), len(st.s.All()))
					}
					return nil
				}},
			}, lawtest.WithMinSteps(1000))
		})
	}
}

// ------------------------------------------------------------------------- H3

type lawH3 struct {
	s     *Store
	cfg   Config
	model map[string]int // highest rank accepted per ID since the fact last left the store
}

func TestLaw_H3_HigherRankNeverReplacedByLower(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawH3]{
		Name: "H3 a higher-ranked source is never replaced by a lower-ranked one",
		Setup: func(r *rand.Rand) *lawH3 {
			cfg := lawConfig(r)
			return &lawH3{s: mustStore(t, cfg), cfg: cfg, model: map[string]int{}}
		},
		Actions: []lawtest.Action[*lawH3]{{Name: "add", Weight: 1, Run: func(st *lawH3, r *rand.Rand) (string, error) {
			f := lawLiveFact(r)
			id := lawID(f)
			desc := "Add" + lawDesc(f)
			pre, had := st.s.Get(id)
			res, err := st.s.Add(f)
			if err != nil {
				return desc, err
			}
			st.model[id] = max(st.model[id], lawRank(st.cfg, f.Source))
			if _, ok := st.model[id]; !ok {
				st.model[id] = lawRank(st.cfg, f.Source)
			}
			for _, e := range res.Evicted {
				delete(st.model, e)
			}
			if !had {
				return desc, nil
			}
			post, ok := st.s.Get(id)
			if !ok {
				return desc, errors.New("an existing fact vanished on re-Add")
			}
			if lawRank(st.cfg, post.Source) < lawRank(st.cfg, pre.Source) {
				return desc, fmt.Errorf("rank fell from %q (%d) to %q (%d)", pre.Source, lawRank(st.cfg, pre.Source), post.Source, lawRank(st.cfg, post.Source))
			}
			if lawRank(st.cfg, f.Source) < lawRank(st.cfg, pre.Source) && (!lawSame(pre, post) || res.Outcome != Rejected) {
				return desc, fmt.Errorf("lower-ranked %q touched the stored %q: outcome %v", f.Source, pre.Source, res.Outcome)
			}
			return desc, nil
		}}},
		Invariants: []func(*lawH3) error{func(st *lawH3) error {
			all := st.s.All()
			if len(all) != len(st.model) {
				return fmt.Errorf("store holds %d facts, model %d", len(all), len(st.model))
			}
			for _, f := range all {
				if got, want := lawRank(st.cfg, f.Source), st.model[f.ID]; got != want {
					return fmt.Errorf("fact %q ranks %d, want the highest ever accepted %d", f.ID, got, want)
				}
			}
			return nil
		}},
	}, lawtest.WithMinSteps(2000))
}

// ------------------------------------------------------------------------- H4

type lawH4 struct {
	t    *testing.T
	cfg  Config
	pool []Fact
}

func (w *lawH4) build(order []Fact) map[string][2]float64 {
	s := mustStore(w.t, w.cfg)
	for _, f := range order {
		if _, err := s.Add(f); err != nil {
			w.t.Fatalf("Add: %v", err)
		}
	}
	out := map[string][2]float64{}
	for _, f := range s.All() {
		out[f.ID] = [2]float64{float64(lawRank(w.cfg, f.Source)), f.Confidence}
	}
	return out
}

func TestLaw_H4_AddOrderIndependent(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawH4]{
		Name: "H4 the final (rank, confidence) of a fact does not depend on Add order",
		Setup: func(r *rand.Rand) *lawH4 {
			cfg := lawConfig(r)
			cfg.MaxFacts = 0 // eviction is order dependent by design; the law is about merging
			return &lawH4{t: t, cfg: cfg}
		},
		Actions: []lawtest.Action[*lawH4]{{Name: "append", Weight: 1, Run: func(w *lawH4, r *rand.Rand) (string, error) {
			f := lawLiveFact(r)
			w.pool = append(w.pool, f)
			return "pool+=" + lawDesc(f), nil
		}}},
		Invariants: []func(*lawH4) error{func(w *lawH4) error {
			want := map[string][2]float64{}
			for _, f := range w.pool {
				k := [2]float64{float64(lawRank(w.cfg, f.Source)), lawClamp(f.Confidence)}
				if old, ok := want[lawID(f)]; !ok || k[0] > old[0] || k[0] == old[0] && k[1] > old[1] {
					want[lawID(f)] = k
				}
			}
			rev := slices.Clone(w.pool)
			slices.Reverse(rev)
			shuf := slices.Clone(w.pool)
			rand.New(rand.NewSource(int64(len(w.pool)))).Shuffle(len(shuf), func(i, j int) { shuf[i], shuf[j] = shuf[j], shuf[i] })
			for name, order := range map[string][]Fact{"forward": w.pool, "reversed": rev, "shuffled": shuf} {
				if got := w.build(order); !reflect.DeepEqual(got, want) {
					return fmt.Errorf("%s order gave %v, want the (rank, confidence) maximum %v", name, got, want)
				}
			}
			return nil
		}},
	}, lawtest.WithMinSteps(2000))
}

// ------------------------------------------------------------------------- H5

func TestLaw_H5_AddTwiceIsNoOp(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "H5 adding the same fact twice is a no-op; the second is Rejected",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: append(lawChaosActions(), lawtest.Action[*lawSt]{Name: "addTwice", Weight: 8, Run: func(st *lawSt, r *rand.Rand) (string, error) {
			f := lawFact(r)
			desc := "Add twice " + lawDesc(f)
			if _, err := st.s.Add(f); err != nil {
				return desc, err
			}
			before := lawCopyFacts(st.s.All())
			res, err := st.s.Add(f)
			if err != nil {
				return desc, err
			}
			if res.Outcome != Rejected {
				return desc, fmt.Errorf("second Add outcome %v, want rejected", res.Outcome)
			}
			if len(res.Evicted) > 1 || len(res.Evicted) == 1 && res.Evicted[0] != res.ID {
				return desc, fmt.Errorf("second Add evicted %v", res.Evicted)
			}
			return desc, lawWants(st.s.All(), before, "store after the second Add")
		}}),
	}, lawtest.WithMinSteps(1000))
}

// ------------------------------------------------------------------------- H6

func TestLaw_H6_FailedAddLeavesStoreUnchanged(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "H6 a failed Add leaves the store unchanged",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: append(lawChaosActions(), lawtest.Action[*lawSt]{Name: "badAdd", Weight: 8, Run: func(st *lawSt, r *rand.Rand) (string, error) {
			f := lawFact(r)
			var want error
			switch k := r.Intn(8); k {
			case 0:
				f.Type, want = "", ErrInvalidFact
			case 1:
				f.Source, want = "", ErrInvalidFact
			case 2:
				f.Confidence, want = math.NaN(), ErrInvalidFact
			case 3:
				f.Type, want = "a\x1fb", ErrInvalidFact
			case 4:
				f.Subject, want = "\x1f", ErrInvalidFact
			case 5:
				f.Discriminator, want = "x\x1f", ErrInvalidFact
			default:
				all := st.s.All()
				if len(all) == 0 {
					return "", lawtest.ErrSkip
				}
				e := lawtest.Pick(r, all)
				f.ID, want = e.ID, ErrIdentityMismatch
				if k == 6 {
					f.Type, f.Subject = e.Type+"x", e.Subject
				} else {
					f.Type, f.Subject = e.Type, e.Subject+"x"
				}
			}
			desc := fmt.Sprintf("Add%s (want %v)", lawDesc(f), want)
			before := lawCopyFacts(st.s.All())
			res, err := st.s.Add(f)
			if !errors.Is(err, want) {
				return desc, fmt.Errorf("err = %v, want %v", err, want)
			}
			if !reflect.DeepEqual(res, AddResult{}) {
				return desc, fmt.Errorf("failed Add returned a non-zero result %+v", res)
			}
			return desc, lawWants(st.s.All(), before, "store after a failed Add")
		}}),
	}, lawtest.WithMinSteps(1000))
}

// ------------------------------------------------------------------------- H7

func TestLaw_H7_NoAliasing(t *testing.T) {
	newFact := func(r *rand.Rand) Fact {
		f := lawFact(r)
		f.Prov.Premises = []string{"p1", "p2"}
		e := Tick(5 + r.Intn(10))
		f.Expiry = &e
		return f
	}
	scribble := func(f *Fact) {
		for i := range f.Prov.Premises {
			f.Prov.Premises[i] = "SCRIBBLED"
		}
		f.Prov.Premises = append(f.Prov.Premises[:0], "SCRIBBLED")
		if f.Expiry != nil {
			*f.Expiry = -1000
		}
		f.Payload = "SCRIBBLED"
	}
	unchanged := func(st *lawSt, before []Fact) error {
		return lawWants(st.s.All(), before, "the store after a caller mutated a copy")
	}
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "H7 mutating what was passed in or handed out never changes the store",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: []lawtest.Action[*lawSt]{
			{Name: "addThenMutateInput", Weight: 4, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				f := newFact(r)
				res, err := st.s.Add(f)
				if err != nil {
					return "", err
				}
				before := lawCopyFacts(st.s.All())
				scribble(&f)
				for i := range res.Evicted {
					res.Evicted[i] = "SCRIBBLED"
				}
				return "Add then scribble on the input", unchanged(st, before)
			}},
			{Name: "mutateReads", Weight: 4, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				before := lawCopyFacts(st.s.All())
				if len(before) == 0 {
					return "", lawtest.ErrSkip
				}
				got := st.s.All()
				for i := range got {
					scribble(&got[i])
				}
				for _, f := range st.s.Find(Query{MinConfidence: new(float64)}, -1000) {
					scribble(&f)
				}
				g, _ := st.s.Get(before[r.Intn(len(before))].ID)
				scribble(&g)
				return "scribble on All, Find and Get results", unchanged(st, before)
			}},
			{Name: "fadeResult", Weight: 1, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				res := st.s.Fade(Tick(r.Intn(20)))
				before := lawCopyFacts(st.s.All())
				for _, l := range [][]string{res.Changed, res.Forgotten, res.Invalid} {
					for i := range l {
						l[i] = "SCRIBBLED"
					}
				}
				return "scribble on FadeResult", unchanged(st, before)
			}},
		},
	}, lawtest.WithMinSteps(1000))

	t.Run("config maps", func(t *testing.T) {
		// The store keeps its own copy of the config: a twin built from a pristine
		// clone must behave identically while the caller rewrites its maps.
		lawtest.Run(t, lawtest.Law[*lawTwin]{
			Name: "H7 config maps are cloned by NewStore",
			Setup: func(r *rand.Rand) *lawTwin {
				cfg := lawConfig(r)
				cfg.Fade.DefaultHalfLife = 4
				w := &lawTwin{cfgA: cfg}
				w.a, w.b = mustStore(t, cfg), mustStore(t, lawCloneCfg(cfg))
				return w
			},
			Actions: append(lawTwinActions(), lawtest.Action[*lawTwin]{Name: "scribbleConfig", Weight: 3, Run: func(w *lawTwin, r *rand.Rand) (string, error) {
				for k := range w.cfgA.SourceRanks {
					w.cfgA.SourceRanks[k] = r.Intn(9)
				}
				w.cfgA.SourceRanks["stranger"] = 99
				delete(w.cfgA.SourceRanks, "observed")
				if w.cfgA.Fade.HalfLives == nil {
					w.cfgA.Fade.HalfLives = map[string]int64{}
				}
				w.cfgA.Fade.HalfLives["stranger"] = 1
				w.cfgA.Fade.HalfLives["relayed"] = 1
				delete(w.cfgA.Fade.HalfLives, "observed")
				return "scribble on the caller's config maps", nil
			}}),
			Invariants: []func(*lawTwin) error{lawTwinEqual},
		}, lawtest.WithMinSteps(1000))
	})
}

// -------------------------------------------------------------- twin machinery

// lawTwin drives two stores with the same operations and demands the same
// answers. H35 (determinism), H36 (observers change nothing) and the config
// clone check of H7 are differential laws over it.
type lawTwin struct {
	a, b *Store
	cfgA Config
}

func (w *lawTwin) both(desc string, op func(s *Store) any) (string, error) {
	x, y := op(w.a), op(w.b)
	if !reflect.DeepEqual(x, y) {
		return desc, fmt.Errorf("stores diverged on %s:\n a: %+v\n b: %+v", desc, x, y)
	}
	return desc, nil
}

func lawTwinEqual(w *lawTwin) error {
	if !lawSameFacts(w.a.All(), w.b.All()) || w.a.Len() != w.b.Len() {
		return fmt.Errorf("stores hold different facts:\n a: %v\n b: %v", lawDescs(w.a.All()), lawDescs(w.b.All()))
	}
	return nil
}

func lawTwinActions() []lawtest.Action[*lawTwin] {
	type addOut struct {
		res AddResult
		err string
	}
	return []lawtest.Action[*lawTwin]{
		{Name: "add", Weight: 6, Run: func(w *lawTwin, r *rand.Rand) (string, error) {
			f := lawFact(r)
			if lawtest.Chance(r, 0.1) {
				f.ID = lawtest.Pick(r, []string{"k1", "k2", "k3"})
			}
			return w.both("Add"+lawDesc(f), func(s *Store) any {
				res, err := s.Add(f)
				return addOut{res, fmt.Sprint(err)}
			})
		}},
		{Name: "addBad", Weight: 1, Run: func(w *lawTwin, r *rand.Rand) (string, error) {
			f := lawFact(r)
			f.Confidence = math.NaN()
			return w.both("Add(NaN)", func(s *Store) any {
				res, err := s.Add(f)
				return addOut{res, fmt.Sprint(err)}
			})
		}},
		{Name: "fade", Weight: 2, Run: func(w *lawTwin, r *rand.Rand) (string, error) {
			now := Tick(r.Intn(25))
			return w.both(fmt.Sprintf("Fade(%d)", now), func(s *Store) any { return s.Fade(now) })
		}},
		{Name: "prune", Weight: 1, Run: func(w *lawTwin, r *rand.Rand) (string, error) {
			now := Tick(r.Intn(20) - 3)
			return w.both(fmt.Sprintf("Prune(%d)", now), func(s *Store) any { return s.Prune(now) })
		}},
		{Name: "find", Weight: 3, Run: func(w *lawTwin, r *rand.Rand) (string, error) {
			q, now := lawQuery(r, w.a.All())
			return w.both(fmt.Sprintf("Find(%+v, %d)", q, now), func(s *Store) any { return s.Find(q, now) })
		}},
		{Name: "get", Weight: 1, Run: func(w *lawTwin, r *rand.Rand) (string, error) {
			id := lawID(lawFact(r))
			return w.both("Get("+id+")", func(s *Store) any { f, ok := s.Get(id); return []any{f, ok} })
		}},
	}
}

// -------------------------------------------------------------------- H35, H36

func lawTwinOptions(r *rand.Rand) []Option {
	var opts []Option
	switch r.Intn(3) {
	case 0:
		opts = append(opts, WithFader(lawWildFader))
	case 1:
		opts = append(opts, WithMergePolicy(func(e, in Fact, _ func(string) int) Decision {
			if in.Observed > e.Observed {
				return Replace
			}
			return Keep
		}))
	}
	return opts
}

func TestLaw_H35_Deterministic(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawTwin]{
		Name: "H35 identical configuration and operations give identical results",
		Setup: func(r *rand.Rand) *lawTwin {
			cfg := lawConfig(r)
			opts := lawTwinOptions(r)
			return &lawTwin{a: mustStore(t, lawCloneCfg(cfg), opts...), b: mustStore(t, lawCloneCfg(cfg), opts...)}
		},
		Actions:    lawTwinActions(),
		Invariants: []func(*lawTwin) error{lawTwinEqual},
	}, lawtest.WithMinSteps(2000))
}

func TestLaw_H36_ObserversChangeNothing(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawTwin]{
		Name: "H36 hooks, logger and clock never change outcomes",
		Setup: func(r *rand.Rand) *lawTwin {
			cfg := lawConfig(r)
			opts := lawTwinOptions(r)
			var log strings.Builder
			var tick time.Time
			n := 0
			clock := func() time.Time { // wobbles backwards too
				n++
				tick = tick.Add(time.Duration(n%5-2) * time.Millisecond)
				return tick
			}
			sink := 0
			observed := append(slices.Clone(opts),
				WithHooks(Hooks{
					OnAdd:      func(Fact, AddResult) { sink++ },
					OnAddError: func(Fact, string, error) { sink++ },
					OnFade:     func(FadeResult) { sink++ },
					OnPrune:    func(PruneResult) { sink++ },
					OnDuration: func(string, time.Duration) { sink++ },
				}),
				WithHooks(Hooks{OnAdd: func(Fact, AddResult) { sink-- }}),
				WithLogger(slog.New(slog.NewTextHandler(&log, &slog.HandlerOptions{Level: slog.LevelDebug}))),
				WithClock(clock))
			return &lawTwin{a: mustStore(t, lawCloneCfg(cfg), opts...), b: mustStore(t, lawCloneCfg(cfg), observed...)}
		},
		Actions:    lawTwinActions(),
		Invariants: []func(*lawTwin) error{lawTwinEqual},
	}, lawtest.WithMinSteps(2000))
}

// ------------------------------------------------------------------------- H17

func TestLaw_H17_DefaultFadeOnlyLowersConfidenceAndSettles(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name: "H17 default Fade never raises confidence and changes only Confidence and FadedAt",
		Setup: func(r *rand.Rand) *lawSt {
			st := lawNewSt(t, r, false)
			st.cfg.Fade.DefaultHalfLife = int64(1 + r.Intn(6))
			st.s = mustStore(t, st.cfg)
			return st
		},
		Actions: []lawtest.Action[*lawSt]{
			{Name: "add", Weight: 5, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				f := lawFact(r)
				_, err := st.s.Add(f)
				return "Add" + lawDesc(f), err
			}},
			{Name: "fade", Weight: 3, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				now := Tick(r.Intn(30) - 2)
				desc := fmt.Sprintf("Fade(%d)", now)
				before := lawByID(lawCopyFacts(st.s.All()))
				st.s.Fade(now)
				after := lawByID(st.s.All())
				for id, b := range before {
					a, ok := after[id]
					if !ok {
						if lawExpired(b, now) {
							return desc, fmt.Errorf("expired fact %q was removed by Fade", id)
						}
						continue // forgotten
					}
					if lawExpired(b, now) {
						if !lawSame(a, b) {
							return desc, fmt.Errorf("expired fact %q was modified", id)
						}
						continue
					}
					if a.Confidence > b.Confidence {
						return desc, fmt.Errorf("fact %q confidence rose %v -> %v", id, b.Confidence, a.Confidence)
					}
					if a.FadedAt != max(b.FadedAt, now) {
						return desc, fmt.Errorf("fact %q FadedAt %d, want %d", id, a.FadedAt, max(b.FadedAt, now))
					}
					a.Confidence, a.FadedAt, b.Confidence, b.FadedAt = 0, 0, 0, 0
					if !lawSame(a, b) {
						return desc, fmt.Errorf("fact %q changed beyond Confidence and FadedAt:\n %s\n %s", id, lawDesc(a), lawDesc(b))
					}
				}
				for id := range after {
					if _, ok := before[id]; !ok {
						return desc, fmt.Errorf("Fade created fact %q", id)
					}
				}
				return desc, nil
			}},
		},
	}, lawtest.WithMinSteps(1000))
}

// ------------------------------------------------------------------------- H18

type lawH18 struct {
	x, y  *Store // x: Fade(t1) then Fade(t2); y: Fade(t2)
	clock Tick
	fb    float64
}

func TestLaw_H18_FadeComposes(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawH18]{
		Name: "H18 Fade(t1) then Fade(t2) equals Fade(t2) within float tolerance",
		Setup: func(r *rand.Rand) *lawH18 {
			cfg := lawConfig(r)
			cfg.MaxFacts = 0
			cfg.Fade.DefaultHalfLife = int64(1 + r.Intn(8))
			w := &lawH18{x: mustStore(t, lawCloneCfg(cfg)), y: mustStore(t, lawCloneCfg(cfg)), fb: cfg.Fade.ForgetBelow}
			for range 3 + r.Intn(10) {
				f := lawFact(r)
				f.Expiry = nil // a fact that expires between t1 and t2 is faded by one path only
				for _, s := range []*Store{w.x, w.y} {
					if _, err := s.Add(f); err != nil {
						t.Fatal(err)
					}
				}
			}
			return w
		},
		Actions: []lawtest.Action[*lawH18]{{Name: "fadeBoth", Weight: 1, Run: func(w *lawH18, r *rand.Rand) (string, error) {
			t1 := w.clock + Tick(r.Intn(8))
			t2 := t1 + Tick(r.Intn(12))
			w.clock = t2
			w.x.Fade(t1)
			w.x.Fade(t2)
			w.y.Fade(t2)
			return fmt.Sprintf("Fade(%d); Fade(%d) vs Fade(%d)", t1, t2, t2), nil
		}}},
		Invariants: []func(*lawH18) error{func(w *lawH18) error {
			xs, ys := lawByID(w.x.All()), lawByID(w.y.All())
			for id, x := range xs {
				y, ok := ys[id]
				if !ok {
					// forgotten on one path only: must be a borderline case
					if math.Abs(x.Confidence-w.fb) > 1e-9 {
						return fmt.Errorf("fact %q survived composed Fade at %v but single Fade forgot it (forget_below %v)", id, x.Confidence, w.fb)
					}
					continue
				}
				if math.Abs(x.Confidence-y.Confidence) > 1e-9 {
					return fmt.Errorf("fact %q: composed %v, single %v", id, x.Confidence, y.Confidence)
				}
				if x.FadedAt != y.FadedAt {
					return fmt.Errorf("fact %q: FadedAt composed %d, single %d", id, x.FadedAt, y.FadedAt)
				}
			}
			for id, y := range ys {
				if _, ok := xs[id]; !ok && math.Abs(y.Confidence-w.fb) > 1e-9 {
					return fmt.Errorf("fact %q survived single Fade at %v but composed Fade forgot it (forget_below %v)", id, y.Confidence, w.fb)
				}
			}
			return nil
		}},
	}, lawtest.WithMinSteps(500))
}

// ------------------------------------------------------------------------- H19

func TestLaw_H19_HalfLife(t *testing.T) {
	r := rand.New(rand.NewSource(19))
	within := func(got, want float64) bool { return math.Abs(got-want) <= 1e-12 }
	for i := range 300 {
		h := int64(1 + r.Intn(500))
		c := 0.05 + 0.95*r.Float64()
		obs := Tick(r.Intn(1000)) // FadedAt 0 means never faded, so the spec assumes non-negative Observed
		cfg := DefaultConfig()
		cfg.Fade.DefaultHalfLife = int64(1 + r.Intn(500))
		cfg.Fade.HalfLives = map[string]int64{"relayed": h, "observed": 0}
		s := mustStore(t, cfg)
		for _, src := range []string{"relayed", "observed", "stranger"} {
			if _, err := s.Add(Fact{ID: src, Type: "t", Source: src, Confidence: c, Observed: obs}); err != nil {
				t.Fatal(err)
			}
		}
		s.Fade(obs + Tick(h))
		get := func(id string) Fact { f, _ := s.Get(id); return f }
		if got := get("relayed").Confidence; !within(got, c/2) {
			t.Fatalf("case %d: one half-life of %d took %v to %v, want %v", i, h, c, got, c/2)
		}
		if got := get("observed").Confidence; got != c {
			t.Fatalf("case %d: half-life 0 faded %v to %v", i, c, got)
		}
		d := cfg.Fade.DefaultHalfLife
		if got, want := get("stranger").Confidence, c*math.Pow(0.5, float64(h)/float64(d)); !within(got, want) {
			t.Fatalf("case %d: default half-life %d gave %v, want %v", i, d, got, want)
		}
		s.Fade(obs + 2*Tick(h))
		if got := get("relayed").Confidence; !within(got, c/4) {
			t.Fatalf("case %d: two half-lives gave %v, want %v", i, got, c/4)
		}
		// far in the future a never-fading source is still untouched
		s.Fade(math.MaxInt64 - 1)
		if got := get("observed").Confidence; got != c {
			t.Fatalf("case %d: half-life 0 faded to %v after a huge elapsed time", i, got)
		}
		if got := get("relayed").Confidence; got < 0 || got > c/4 {
			t.Fatalf("case %d: huge elapsed left %v", i, got)
		}
	}
}

// ------------------------------------------------------------------------- H20

func TestLaw_H20_PruneRemovesExactlyExpired(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "H20 Prune removes exactly the facts with Expiry <= now; a second Prune removes nothing",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: []lawtest.Action[*lawSt]{
			{Name: "add", Weight: 5, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				f := lawFact(r)
				_, err := st.s.Add(f)
				return "Add" + lawDesc(f), err
			}},
			{Name: "prune", Weight: 3, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				now := Tick(r.Intn(20) - 3)
				desc := fmt.Sprintf("Prune(%d)", now)
				before := lawCopyFacts(st.s.All())
				var keep []Fact
				for _, f := range before {
					if !lawExpired(f, now) {
						keep = append(keep, f)
					}
				}
				if n := st.s.Prune(now); n != len(before)-len(keep) {
					return desc, fmt.Errorf("Prune returned %d, want %d", n, len(before)-len(keep))
				}
				if err := lawWants(st.s.All(), keep, "store after Prune"); err != nil {
					return desc, err
				}
				if n := st.s.Prune(now); n != 0 {
					return desc, fmt.Errorf("second Prune removed %d", n)
				}
				return desc, lawWants(st.s.All(), keep, "store after the second Prune")
			}},
		},
	}, lawtest.WithMinSteps(1000))
}

// -------------------------------------------------------------------------- L1

func TestLaw_L1_DerivedID(t *testing.T) {
	t.Run("format", func(t *testing.T) {
		s := mustStore(t, DefaultConfig())
		res, err := s.Add(Fact{Type: "T", Subject: "S", Discriminator: "D", Source: "observed"})
		if err != nil || res.ID != "T\x1fS\x1fD" {
			t.Fatalf("ID %q, err %v", res.ID, err)
		}
		if f, ok := s.Get(res.ID); !ok || f.ID != res.ID {
			t.Fatalf("Get(%q) = %v, %v", res.ID, f, ok)
		}
		if res, _ := s.Add(Fact{ID: "mine", Type: "T", Source: "observed"}); res.ID != "mine" {
			t.Fatalf("explicit ID replaced by %q", res.ID)
		}
	})
	t.Run("distinct triples never collide", func(t *testing.T) {
		// Every triple over a pool that includes the empty string and strings that
		// would collide under a naive concatenation or a weak separator.
		pool := []string{"", "a", "b", "ab", "a b", " ", "a|b", "a,b", "\x1e", "\x00"}
		s := mustStore(t, Config{})
		want := 0
		for _, ty := range pool[1:] {
			for _, su := range pool {
				for _, di := range pool {
					res, err := s.Add(Fact{Type: ty, Subject: su, Discriminator: di, Source: "x"})
					if err != nil || res.Outcome != Inserted {
						t.Fatalf("(%q,%q,%q): outcome %v, err %v; distinct triples must be distinct facts", ty, su, di, res.Outcome, err)
					}
					want++
				}
			}
		}
		if s.Len() != want {
			t.Fatalf("Len %d, want %d", s.Len(), want)
		}
	})
	t.Run("the separator is rejected in every part", func(t *testing.T) {
		for _, sep := range []string{"\x1f", "a\x1f", "\x1fa", "a\x1fb", "\x1f\x1f"} {
			for part := range 3 {
				f := Fact{Type: "t", Subject: "s", Discriminator: "d", Source: "x"}
				switch part {
				case 0:
					f.Type = sep
				case 1:
					f.Subject = sep
				case 2:
					f.Discriminator = sep
				}
				s := mustStore(t, DefaultConfig())
				if _, err := s.Add(f); !errors.Is(err, ErrInvalidFact) || s.Len() != 0 {
					t.Errorf("part %d = %q: err %v, Len %d", part, sep, err, s.Len())
				}
			}
		}
	})
}

// -------------------------------------------------------------------------- L2

func TestLaw_L2_ClampingAndValidation(t *testing.T) {
	cases := []struct{ in, want float64 }{
		{1.0000001, 1}, {2, 1}, {math.MaxFloat64, 1}, {math.Inf(1), 1},
		{-0.0000001, 0}, {-2, 0}, {-math.MaxFloat64, 0}, {math.Inf(-1), 0},
		{0, 0}, {1, 1}, {0.5, 0.5}, {math.SmallestNonzeroFloat64, math.SmallestNonzeroFloat64},
	}
	for _, c := range cases {
		s := mustStore(t, DefaultConfig())
		res, err := s.Add(Fact{Type: "t", Source: "observed", Confidence: c.in})
		if err != nil {
			t.Fatalf("Add(%v): %v", c.in, err)
		}
		if got, _ := s.Get(res.ID); got.Confidence != c.want {
			t.Errorf("Add(%v) stored %v, want %v", c.in, got.Confidence, c.want)
		}
	}
	t.Run("clamped before merging", func(t *testing.T) {
		s := mustStore(t, DefaultConfig())
		s.Add(Fact{Type: "t", Source: "observed", Confidence: 1})
		if res, _ := s.Add(Fact{Type: "t", Source: "observed", Confidence: math.Inf(1)}); res.Outcome != Rejected {
			t.Errorf("+Inf over 1 gave %v, want rejected (equal after clamping)", res.Outcome)
		}
		s.Add(Fact{Type: "u", Source: "observed", Confidence: 0})
		if res, _ := s.Add(Fact{Type: "u", Source: "observed", Confidence: math.Inf(-1)}); res.Outcome != Rejected {
			t.Errorf("-Inf over 0 gave %v, want rejected", res.Outcome)
		}
	})
	t.Run("rejected inputs", func(t *testing.T) {
		for name, f := range map[string]Fact{
			"NaN":          {Type: "t", Source: "observed", Confidence: math.NaN()},
			"empty type":   {Source: "observed", Confidence: 0.5},
			"empty source": {Type: "t", Confidence: 0.5},
			"both empty":   {Confidence: 0.5},
		} {
			s := mustStore(t, DefaultConfig())
			if _, err := s.Add(f); !errors.Is(err, ErrInvalidFact) || s.Len() != 0 {
				t.Errorf("%s: err %v, Len %d", name, err, s.Len())
			}
		}
	})
}

// -------------------------------------------------------------------------- L3

func TestLaw_L3_OutcomeMatchesLen(t *testing.T) {
	sawSelfEvict, sawReplaced := false, false
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "L3 Outcome is consistent with Len and AddResult.Size",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: []lawtest.Action[*lawSt]{
			{Name: "add", Weight: 6, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				f := lawFact(r)
				desc := "Add" + lawDesc(f)
				before := st.s.Len()
				res, err := st.s.Add(f)
				if err != nil {
					return desc, err
				}
				after := st.s.Len()
				if res.Size != after {
					return desc, fmt.Errorf("Size %d != Len %d", res.Size, after)
				}
				_, present := st.s.Get(res.ID)
				switch res.Outcome {
				case Inserted:
					if after != before+1-len(res.Evicted) || !present || slices.Contains(res.Evicted, res.ID) {
						return desc, fmt.Errorf("Inserted: Len %d -> %d, evicted %v, present %v", before, after, res.Evicted, present)
					}
				case Replaced:
					sawReplaced = true
					if after != before || len(res.Evicted) != 0 || !present {
						return desc, fmt.Errorf("Replaced: Len %d -> %d, evicted %v", before, after, res.Evicted)
					}
				case Rejected:
					if after != before {
						return desc, fmt.Errorf("Rejected: Len %d -> %d", before, after)
					}
					if len(res.Evicted) > 0 {
						sawSelfEvict = true
						if !slices.Equal(res.Evicted, []string{res.ID}) || present {
							return desc, fmt.Errorf("Rejected by the cap: evicted %v, present %v", res.Evicted, present)
						}
					}
				default:
					return desc, fmt.Errorf("unknown outcome %v", res.Outcome)
				}
				return desc, nil
			}},
			{Name: "fade", Weight: 1, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				st.s.Fade(Tick(r.Intn(25)))
				return "Fade", nil
			}},
		},
	}, lawtest.WithMinSteps(1000))
	if !sawSelfEvict || !sawReplaced {
		t.Errorf("vacuous: self-eviction seen %v, replacement seen %v", sawSelfEvict, sawReplaced)
	}
}

// -------------------------------------------------------------------------- L4

type lawL4 struct {
	s     *Store
	cfg   Config
	model map[string]Fact
}

func (m *lawL4) weakest() string {
	var best *Fact
	for _, id := range slices.Sorted(maps.Keys(m.model)) {
		f := m.model[id]
		if best == nil {
			best = &f
			continue
		}
		ra, rb := lawRank(m.cfg, f.Source), lawRank(m.cfg, best.Source)
		if ra < rb || ra == rb && (f.Confidence < best.Confidence || f.Confidence == best.Confidence && f.Observed < best.Observed) {
			best = &f
		}
	}
	return best.ID
}

func TestLaw_L4_EvictionOrder(t *testing.T) {
	sawOwn := false
	lawtest.Run(t, lawtest.Law[*lawL4]{
		Name: "L4 eviction removes lowest rank, lowest confidence, oldest Observed, smallest ID",
		Setup: func(r *rand.Rand) *lawL4 {
			cfg := lawConfig(r)
			cfg.MaxFacts = 1 + r.Intn(4)
			return &lawL4{s: mustStore(t, cfg), cfg: cfg, model: map[string]Fact{}}
		},
		Actions: []lawtest.Action[*lawL4]{{Name: "add", Weight: 1, Run: func(m *lawL4, r *rand.Rand) (string, error) {
			f := lawFact(r)
			f.Expiry, f.FadedAt = nil, 0
			desc := "Add" + lawDesc(f)
			f.ID = lawID(f)
			nf := lawCopyFact(f)
			nf.Confidence = lawClamp(nf.Confidence)
			var wantOut Outcome
			var wantEv []string
			if ex, ok := m.model[f.ID]; !ok {
				m.model[f.ID] = nf
				wantOut = Inserted
				for len(m.model) > m.cfg.MaxFacts {
					id := m.weakest()
					delete(m.model, id)
					wantEv = append(wantEv, id)
				}
				if slices.Contains(wantEv, f.ID) {
					wantOut = Rejected
					sawOwn = true
				}
			} else if re, ri := lawRank(m.cfg, ex.Source), lawRank(m.cfg, nf.Source); ri > re || ri == re && nf.Confidence > ex.Confidence {
				m.model[f.ID] = nf
				wantOut = Replaced
			}
			res, err := m.s.Add(f)
			if err != nil {
				return desc, err
			}
			if res.Outcome != wantOut || !lawEmptyEq(res.Evicted, wantEv) || res.Size != len(m.model) {
				return desc, fmt.Errorf("got outcome %v evicted %v size %d; want %v %v %d", res.Outcome, res.Evicted, res.Size, wantOut, wantEv, len(m.model))
			}
			return desc, nil
		}}},
		Invariants: []func(*lawL4) error{func(m *lawL4) error {
			want := make([]Fact, 0, len(m.model))
			for _, id := range slices.Sorted(maps.Keys(m.model)) {
				want = append(want, m.model[id])
			}
			return lawWants(m.s.All(), want, "store contents")
		}},
	}, lawtest.WithMinSteps(2000))
	if !sawOwn {
		t.Error("vacuous: no Add ever evicted itself")
	}
}

// -------------------------------------------------------------------------- L5

func TestLaw_L5_IdentityMismatch(t *testing.T) {
	sawMismatch, sawMerge := false, false
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "L5 reusing an ID with a different Type or Subject gives ErrIdentityMismatch and changes nothing",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: []lawtest.Action[*lawSt]{{Name: "addExplicitID", Weight: 1, Run: func(st *lawSt, r *rand.Rand) (string, error) {
			f := lawFact(r)
			f.ID = lawtest.Pick(r, []string{"k1", "k2", "k3"})
			desc := "Add" + lawDesc(f)
			before := lawCopyFacts(st.s.All())
			existing, had := st.s.Get(f.ID)
			res, err := st.s.Add(f)
			if had && (existing.Type != f.Type || existing.Subject != f.Subject) {
				sawMismatch = true
				if !errors.Is(err, ErrIdentityMismatch) || errors.Is(err, ErrInvalidFact) {
					return desc, fmt.Errorf("err = %v, want ErrIdentityMismatch", err)
				}
				if !reflect.DeepEqual(res, AddResult{}) {
					return desc, fmt.Errorf("result %+v on error", res)
				}
				return desc, lawWants(st.s.All(), before, "store after a mismatch")
			}
			if had {
				sawMerge = true // a different Discriminator alone is not a mismatch
			}
			return desc, err
		}}},
	}, lawtest.WithMinSteps(1000))
	if !sawMismatch || !sawMerge {
		t.Errorf("vacuous: mismatch seen %v, merge seen %v", sawMismatch, sawMerge)
	}
}

// -------------------------------------------------------------------------- L6

type lawL6 struct {
	s             *Store
	adds, addErrs int
	fades, prunes int
	lastAdd       *[2]any
	lastErr       *[3]any
	order         []string
}

func TestLaw_L6_HooksFireOncePerAdd(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*lawL6]{
		Name: "L6 a failed Add fires OnAddError once and never OnAdd; a successful Add fires OnAdd once",
		Setup: func(r *rand.Rand) *lawL6 {
			w := &lawL6{}
			cfg := lawConfig(r)
			w.s = mustStore(t, cfg,
				WithHooks(Hooks{
					OnAdd:      func(f Fact, res AddResult) { w.adds++; w.lastAdd = &[2]any{f, res}; w.order = append(w.order, "add1") },
					OnAddError: func(f Fact, reason string, err error) { w.addErrs++; w.lastErr = &[3]any{f, reason, err} },
					OnFade:     func(FadeResult) { w.fades++ },
					OnPrune:    func(PruneResult) { w.prunes++ },
				}),
				WithHooks(Hooks{OnAdd: func(Fact, AddResult) { w.order = append(w.order, "add2") }}))
			return w
		},
		Actions: []lawtest.Action[*lawL6]{
			{Name: "add", Weight: 6, Run: func(w *lawL6, r *rand.Rand) (string, error) {
				f := lawFact(r)
				switch r.Intn(6) {
				case 0:
					f.Type = ""
				case 1:
					f.Confidence = math.NaN()
				case 2:
					if all := w.s.All(); len(all) > 0 {
						e := lawtest.Pick(r, all)
						f.ID, f.Type, f.Subject = e.ID, e.Type+"x", e.Subject
					}
				}
				desc := "Add" + lawDesc(f)
				w.lastAdd, w.lastErr, w.order = nil, nil, nil
				a0, e0 := w.adds, w.addErrs
				res, err := w.s.Add(f)
				if err != nil {
					if w.addErrs != e0+1 || w.adds != a0 || w.lastErr == nil {
						return desc, fmt.Errorf("failed Add: OnAddError x%d, OnAdd x%d", w.addErrs-e0, w.adds-a0)
					}
					gf := w.lastErr[0].(Fact)
					if !lawSame(gf, f) {
						return desc, fmt.Errorf("OnAddError fact %s is not the fact as passed %s", lawDesc(gf), lawDesc(f))
					}
					wantReason := AddErrorInvalid
					if errors.Is(err, ErrIdentityMismatch) {
						wantReason = AddErrorIdentityMismatch
					}
					if w.lastErr[1] != wantReason || w.lastErr[2] != err {
						return desc, fmt.Errorf("OnAddError reason %v err %v; want %s %v", w.lastErr[1], w.lastErr[2], wantReason, err)
					}
					return desc, nil
				}
				if w.adds != a0+1 || w.addErrs != e0 || w.lastAdd == nil {
					return desc, fmt.Errorf("successful Add (%v): OnAdd x%d, OnAddError x%d", res.Outcome, w.adds-a0, w.addErrs-e0)
				}
				if got := w.lastAdd[1].(AddResult); !reflect.DeepEqual(got, res) || w.lastAdd[0].(Fact).ID != res.ID {
					return desc, fmt.Errorf("OnAdd got %+v / ID %q, Add returned %+v", got, w.lastAdd[0].(Fact).ID, res)
				}
				if !slices.Equal(w.order, []string{"add1", "add2"}) {
					return desc, fmt.Errorf("hook order %v", w.order)
				}
				return desc, nil
			}},
			{Name: "readsAreSilent", Weight: 2, Run: func(w *lawL6, r *rand.Rand) (string, error) {
				a, e := w.adds, w.addErrs
				w.s.Get("k1")
				w.s.All()
				w.s.Len()
				w.s.Find(Query{}, 0)
				if w.adds != a || w.addErrs != e {
					return "reads", errors.New("a read fired an Add hook")
				}
				return "Get/All/Len/Find", nil
			}},
			{Name: "fade", Weight: 1, Run: func(w *lawL6, r *rand.Rand) (string, error) {
				n := w.fades
				w.s.Fade(Tick(r.Intn(10)))
				if w.fades != n+1 {
					return "Fade", errors.New("OnFade did not fire exactly once")
				}
				return "Fade", nil
			}},
			{Name: "prune", Weight: 1, Run: func(w *lawL6, r *rand.Rand) (string, error) {
				n, a, e := w.prunes, w.adds, w.addErrs
				w.s.Prune(Tick(r.Intn(10)))
				if w.prunes != n+1 || w.adds != a || w.addErrs != e {
					return "Prune", errors.New("OnPrune did not fire exactly once, or an Add hook fired")
				}
				return "Prune", nil
			}},
		},
	}, lawtest.WithMinSteps(1000))
}

// -------------------------------------------------------------------------- L7

func TestLaw_L7_RankThenConfidence(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	confs := []float64{0, 0.2, 0.5, 0.5, 1, math.NaN(), math.Inf(1), -1}
	for i := range 3000 {
		ranks := map[string]int{}
		for _, s := range lawSources {
			ranks[s] = r.Intn(3) - 1
		}
		rank := func(s string) int { return ranks[s] }
		mk := func() Fact {
			f := lawFact(r)
			f.Confidence = lawtest.Pick(r, confs)
			f.ID = fmt.Sprint(r.Intn(3))
			return f
		}
		a, b := mk(), mk()
		d1, d2 := RankThenConfidence(a, b, rank), RankThenConfidence(b, a, rank)
		if d1 == Replace && d2 == Replace {
			t.Fatalf("case %d: Replace in both directions for %s and %s", i, lawDesc(a), lawDesc(b))
		}
		if d1 != RankThenConfidence(a, b, rank) {
			t.Fatalf("case %d: not pure", i)
		}
		// only Source and Confidence matter
		a2, b2 := lawCopyFact(a), lawCopyFact(b)
		a2.ID, a2.Observed, a2.Payload, a2.Private, a2.Prov = "other", 99, "p", !a.Private, Provenance{From: "z"}
		b2.ID, b2.Observed, b2.Payload, b2.Private, b2.Prov = "other2", -99, "q", !b.Private, Provenance{Hops: 4}
		if RankThenConfidence(a2, b2, rank) != d1 {
			t.Fatalf("case %d: decision depends on fields other than Source and Confidence", i)
		}
		if RankThenConfidence(a, a, rank) != Keep {
			t.Fatalf("case %d: a fact replaces an equal copy of itself: %s", i, lawDesc(a))
		}
		// with real confidences the decision is a strict order on (rank, confidence)
		want := Keep
		if rb, ra := rank(b.Source), rank(a.Source); rb > ra || rb == ra && b.Confidence > a.Confidence {
			want = Replace
		}
		if d1 != want {
			t.Fatalf("case %d: %s <- %s gave %v, want %v", i, lawDesc(a), lawDesc(b), d1, want)
		}
		if !math.IsNaN(a.Confidence) && !math.IsNaN(b.Confidence) {
			c := mk()
			if !math.IsNaN(c.Confidence) && d1 == Replace && RankThenConfidence(b, c, rank) == Replace && RankThenConfidence(a, c, rank) != Replace {
				t.Fatalf("case %d: Replace is not transitive", i)
			}
		}
	}
	t.Run("equal facts", func(t *testing.T) {
		rank := func(string) int { return 1 }
		f := Fact{Source: "s", Confidence: 0.4}
		if RankThenConfidence(f, f, rank) != Keep {
			t.Error("equal facts must Keep")
		}
	})
}

// ---------------------------------------------------------------------- L8, L9

func TestLaw_L8_FindFilters(t *testing.T) {
	sawFloorEdge, sawExpiryEdge, sawNaN := false, false, false
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "L8 Find is the unexpired, floor-inclusive, exact conjunction over All, in ascending ID order",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: []lawtest.Action[*lawSt]{
			{Name: "add", Weight: 6, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				f := lawFact(r)
				_, err := st.s.Add(f)
				return "Add" + lawDesc(f), err
			}},
			{Name: "find", Weight: 6, Run: func(st *lawSt, r *rand.Rand) (string, error) {
				all := st.s.All()
				q, now := lawQuery(r, all)
				floor := st.cfg.QueryFloor
				if q.MinConfidence != nil {
					floor = *q.MinConfidence
					sawNaN = sawNaN || math.IsNaN(floor)
				}
				var want []Fact
				for _, f := range all {
					if q.Type != "" && f.Type != q.Type || q.Subject != "" && f.Subject != q.Subject ||
						len(q.Sources) > 0 && !slices.Contains(q.Sources, f.Source) ||
						!(f.Confidence >= floor) || lawExpired(f, now) {
						continue
					}
					want = append(want, f)
					sawFloorEdge = sawFloorEdge || f.Confidence == floor
				}
				for _, f := range all {
					sawExpiryEdge = sawExpiryEdge || f.Expiry != nil && *f.Expiry == now
				}
				desc := fmt.Sprintf("Find(%+v floor=%v, now=%d)", q, floor, now)
				got := st.s.Find(q, now)
				if !lawSameFacts(got, want) {
					return desc, fmt.Errorf("got %v\n want %v", lawDescs(got), lawDescs(want))
				}
				if !slices.IsSorted(lawIDs(got)) {
					return desc, fmt.Errorf("not in ascending ID order: %v", lawIDs(got))
				}
				return desc, nil
			}},
		},
	}, lawtest.WithMinSteps(1000))
	if !sawFloorEdge || !sawExpiryEdge || !sawNaN {
		t.Errorf("vacuous: floor edge %v, expiry==now %v, NaN floor %v", sawFloorEdge, sawExpiryEdge, sawNaN)
	}
}

func TestLaw_L8_FindDefaultsToQueryFloor(t *testing.T) {
	for _, floor := range []float64{0, 0.2, 0.5, 1} {
		cfg := DefaultConfig()
		cfg.QueryFloor = floor
		s := mustStore(t, cfg)
		for i, c := range []float64{0, 0.2, 0.5, 0.9, 1} {
			s.Add(Fact{Type: "t", Subject: fmt.Sprint(i), Source: "observed", Confidence: c})
		}
		for _, f := range s.Find(Query{}, 0) {
			if f.Confidence < floor {
				t.Errorf("floor %v returned confidence %v", floor, f.Confidence)
			}
		}
		if got := len(s.Find(Query{}, 0)); got != map[float64]int{0: 5, 0.2: 4, 0.5: 3, 1: 1}[floor] {
			t.Errorf("floor %v returned %d facts (floor is inclusive)", floor, got)
		}
		zero := 0.0
		if len(s.Find(Query{MinConfidence: &zero}, 0)) != 5 {
			t.Errorf("explicit floor 0 must override the %v default", floor)
		}
	}
}

func TestLaw_L9_GetAndAllAreRaw(t *testing.T) {
	sawHiddenByFloor, sawExpired := false, false
	lawtest.Run(t, lawtest.Law[*lawSt]{
		Name:  "L9 Get ignores floor and expiry; All includes expired facts; All is ascending",
		Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, false) },
		Actions: append(lawChaosActions(), lawtest.Action[*lawSt]{Name: "reads", Weight: 5, Run: func(st *lawSt, r *rand.Rand) (string, error) {
			all := st.s.All()
			now := Tick(r.Intn(20) - 3)
			visible := lawByID(st.s.Find(Query{}, now))
			for _, f := range all {
				g, ok := st.s.Get(f.ID)
				if !ok || !lawSame(g, f) {
					return "Get", fmt.Errorf("Get(%q) = %v, %v; All has %s", f.ID, g, ok, lawDesc(f))
				}
				if _, v := visible[f.ID]; !v {
					sawHiddenByFloor = sawHiddenByFloor || !lawExpired(f, now) && f.Confidence < st.cfg.QueryFloor
					sawExpired = sawExpired || lawExpired(f, now)
				}
			}
			if !slices.IsSorted(lawIDs(all)) || len(all) != st.s.Len() {
				return "All", fmt.Errorf("All %v, Len %d", lawIDs(all), st.s.Len())
			}
			if _, ok := st.s.Get("no such id"); ok {
				return "Get", errors.New("Get found a fact that was never added")
			}
			return fmt.Sprintf("Get/All/Find at %d", now), nil
		}}),
	}, lawtest.WithMinSteps(1000))
	if !sawHiddenByFloor || !sawExpired {
		t.Errorf("vacuous: hidden by floor %v, expired %v", sawHiddenByFloor, sawExpired)
	}
}

// ------------------------------------------------------- the Fade oracle (L10-L13)

type lawOut struct {
	c      float64
	forget bool
}

type lawSeen struct {
	f            Fact
	now, elapsed Tick
}

type lawFadeMode struct {
	extreme    bool // ticks at the int64 limits
	nanP       float64
	boundaryP  float64
	expiredTop float64 // chance a fact is given an Expiry near now
}

type lawFadeSt struct {
	s      *Store
	cfg    Config
	mode   lawFadeMode
	script map[string]lawOut
	seen   map[string]lawSeen
	calls  []string
}

var lawExtremes = []Tick{math.MinInt64, math.MinInt64 + 1, -1 << 62, -2, -1, 0, 1, 2, 1 << 62, math.MaxInt64 - 1, math.MaxInt64}

func lawElapsed(now, settled Tick) Tick {
	d := new(big.Int).Sub(big.NewInt(int64(now)), big.NewInt(int64(settled)))
	switch {
	case d.Sign() <= 0:
		return 0
	case !d.IsInt64():
		return math.MaxInt64
	}
	return Tick(d.Int64())
}

func (st *lawFadeSt) tick(r *rand.Rand) Tick {
	if st.mode.extreme && lawtest.Chance(r, 0.7) {
		return lawtest.Pick(r, lawExtremes)
	}
	return Tick(r.Intn(30) - 5)
}

func lawFadeLaw(t *testing.T, name string, mode lawFadeMode) lawtest.Law[*lawFadeSt] {
	return lawtest.Law[*lawFadeSt]{
		Name: name,
		Setup: func(r *rand.Rand) *lawFadeSt {
			cfg := lawConfig(r)
			cfg.Fade.ForgetBelow = lawtest.Pick(r, []float64{0, 0.3, 0.5})
			st := &lawFadeSt{cfg: cfg, mode: mode, script: map[string]lawOut{}, seen: map[string]lawSeen{}}
			st.s = mustStore(t, cfg, WithFader(func(f Fact, now, elapsed Tick) (float64, bool) {
				st.calls = append(st.calls, f.ID)
				st.seen[f.ID] = lawSeen{lawCopyFact(f), now, elapsed}
				if o, ok := st.script[f.ID]; ok {
					return o.c, o.forget
				}
				return f.Confidence, false
			}))
			return st
		},
		Actions: []lawtest.Action[*lawFadeSt]{
			{Name: "add", Weight: 5, Run: func(st *lawFadeSt, r *rand.Rand) (string, error) {
				f := lawFact(r)
				if st.mode.extreme {
					if lawtest.Chance(r, 0.5) {
						f.Observed = lawtest.Pick(r, lawExtremes)
					}
					if lawtest.Chance(r, 0.5) {
						f.FadedAt = lawtest.Pick(r, lawExtremes)
					}
					if lawtest.Chance(r, 0.3) {
						e := lawtest.Pick(r, lawExtremes)
						f.Expiry = &e
					}
				}
				_, err := st.s.Add(f)
				return "Add" + lawDesc(f), err
			}},
			{Name: "fade", Weight: 4, Run: func(st *lawFadeSt, r *rand.Rand) (string, error) {
				now := st.tick(r)
				fb := st.cfg.Fade.ForgetBelow
				before := lawCopyFacts(st.s.All())
				clear(st.script)
				for _, f := range before {
					if lawtest.Chance(r, 0.2) {
						continue // the fader returns the fact unchanged
					}
					var o lawOut
					switch u := r.Float64(); {
					case u < st.mode.nanP:
						o = lawOut{math.NaN(), lawtest.Chance(r, 0.5)}
					case u < st.mode.nanP+st.mode.boundaryP:
						o = lawOut{lawtest.Pick(r, []float64{fb, math.Nextafter(fb, -1), math.Nextafter(fb, 2), fb, 1, 0}), false}
					default:
						o = lawOut{lawtest.Pick(r, []float64{-0.5, 0, 0.3, 0.6, 1, 7, math.Inf(1), math.Inf(-1), f.Confidence}), lawtest.Chance(r, 0.15)}
					}
					st.script[f.ID] = o
				}
				desc := fmt.Sprintf("Fade(%d)", now)
				st.calls = nil
				clear(st.seen)
				res := st.s.Fade(now)
				return desc, st.check(before, now, res)
			}},
		},
	}
}

func (st *lawFadeSt) check(before []Fact, now Tick, res FadeResult) error {
	fb := st.cfg.Fade.ForgetBelow
	after := lawByID(st.s.All())
	var wantCalls, wantChanged, wantForgot, wantInvalid []string
	for _, b := range before { // ascending ID
		a, present := after[b.ID]
		if lawExpired(b, now) {
			if !present || !lawSame(a, b) {
				return fmt.Errorf("expired fact %q was touched by Fade", b.ID)
			}
			continue
		}
		wantCalls = append(wantCalls, b.ID)
		seen, ok := st.seen[b.ID]
		if !ok {
			return fmt.Errorf("fader not called for %q", b.ID)
		}
		if wantEl := lawElapsed(now, max(b.Observed, b.FadedAt)); seen.now != now || seen.elapsed != wantEl || seen.elapsed < 0 {
			return fmt.Errorf("fact %q: fader saw now %d elapsed %d, want now %d elapsed %d (observed %d, fadedAt %d)", b.ID, seen.now, seen.elapsed, now, wantEl, b.Observed, b.FadedAt)
		}
		if !lawSame(seen.f, b) {
			return fmt.Errorf("fader saw %s, want a copy of %s", lawDesc(seen.f), lawDesc(b))
		}
		out, scripted := st.script[b.ID]
		if !scripted {
			out = lawOut{b.Confidence, false}
		}
		if math.IsNaN(out.c) {
			wantInvalid = append(wantInvalid, b.ID)
			if !present || !lawSame(a, b) {
				return fmt.Errorf("NaN from the fader changed fact %q (forget=%v): now %v", b.ID, out.forget, present)
			}
			continue
		}
		c := lawClamp(out.c)
		if out.forget || c < fb {
			wantForgot = append(wantForgot, b.ID)
			if present {
				return fmt.Errorf("fact %q should be forgotten (forget=%v, c=%v, forget_below=%v)", b.ID, out.forget, c, fb)
			}
			continue
		}
		if !present {
			return fmt.Errorf("fact %q was forgotten with c=%v, forget=%v, forget_below=%v", b.ID, c, out.forget, fb)
		}
		if c != b.Confidence {
			wantChanged = append(wantChanged, b.ID)
		}
		want := lawCopyFact(b)
		want.Confidence, want.FadedAt = c, max(b.FadedAt, now)
		if !lawSame(a, want) {
			return fmt.Errorf("fact %q is now %s, want %s", b.ID, lawDesc(a), lawDesc(want))
		}
	}
	if !lawEmptyEq(st.calls, wantCalls) {
		return fmt.Errorf("fader called for %v, want exactly the unexpired facts in ascending order %v", st.calls, wantCalls)
	}
	for _, c := range []struct {
		name      string
		got, want []string
	}{{"Changed", res.Changed, wantChanged}, {"Forgotten", res.Forgotten, wantForgot}, {"Invalid", res.Invalid, wantInvalid}} {
		if !lawEmptyEq(c.got, c.want) {
			return fmt.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	for _, id := range res.Changed {
		if slices.Contains(res.Forgotten, id) {
			return fmt.Errorf("%q is both changed and forgotten", id)
		}
	}
	if res.Examined != len(wantCalls) || !res.Wired || res.Size != len(after) || res.Size != st.s.Len() {
		return fmt.Errorf("Examined %d (want %d), Wired %v, Size %d (Len %d)", res.Examined, len(wantCalls), res.Wired, res.Size, st.s.Len())
	}
	if len(after) != len(before)-len(wantForgot) {
		return fmt.Errorf("store went from %d to %d facts with %d forgotten", len(before), len(after), len(wantForgot))
	}
	return nil
}

func TestLaw_L10_FadeElapsed(t *testing.T) {
	lawtest.Run(t, lawFadeLaw(t, "L10 elapsed = max(0, now - max(Observed, FadedAt)), saturating at MaxInt64",
		lawFadeMode{extreme: true, expiredTop: 0.3}), lawtest.WithMinSteps(1000))
}

func TestLaw_L11_FadeNaNLeavesFactUnsettled(t *testing.T) {
	lawtest.Run(t, lawFadeLaw(t, "L11 a NaN from the Fader leaves the fact unchanged and unsettled and lists it in Invalid",
		lawFadeMode{nanP: 0.6}), lawtest.WithMinSteps(1000))
}

func TestLaw_L12_FadeForgetting(t *testing.T) {
	lawtest.Run(t, lawFadeLaw(t, "L12 a fact is forgotten iff the Fader says so or the clamped confidence < ForgetBelow",
		lawFadeMode{boundaryP: 0.6}), lawtest.WithMinSteps(1000))
	t.Run("built-in curve reaches ForgetBelow", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.Fade = FadeConfig{HalfLives: map[string]int64{"relayed": 100}, ForgetBelow: 0.15}
		s := mustStore(t, cfg)
		s.Add(Fact{ID: "a", Type: "t", Source: "relayed", Confidence: 0.8})
		s.Add(Fact{ID: "b", Type: "t", Source: "relayed", Confidence: 0.3}) // 0.15 after one half-life: survives only if not below
		if res := s.Fade(200); !slices.Equal(res.Forgotten, []string{"b"}) {
			t.Errorf("Fade(200) forgot %v, want [b]", res.Forgotten)
		}
		if res := s.Fade(300); !slices.Equal(res.Forgotten, []string{"a"}) {
			t.Errorf("Fade(300) forgot %v, want [a]", res.Forgotten)
		}
	})
}

func TestLaw_L13_FadeResultShape(t *testing.T) {
	lawtest.Run(t, lawFadeLaw(t, "L13 Fade skips expired facts; Examined counts unexpired; result lists are sorted and disjoint",
		lawFadeMode{nanP: 0.15, boundaryP: 0.15, expiredTop: 0.5}), lawtest.WithMinSteps(1000))

	t.Run("lists are strictly ascending and disjoint", func(t *testing.T) {
		lawtest.Run(t, lawtest.Law[*lawSt]{
			Name:  "L13 sorted result lists",
			Setup: func(r *rand.Rand) *lawSt { return lawNewSt(t, r, true) },
			Actions: []lawtest.Action[*lawSt]{
				{Name: "add", Weight: 5, Run: func(st *lawSt, r *rand.Rand) (string, error) {
					_, err := st.s.Add(lawFact(r))
					return "Add", err
				}},
				{Name: "fade", Weight: 3, Run: func(st *lawSt, r *rand.Rand) (string, error) {
					res := st.s.Fade(Tick(r.Intn(25)))
					desc := "Fade"
					seen := map[string]bool{}
					for _, l := range [][]string{res.Changed, res.Forgotten, res.Invalid} {
						if !slices.IsSorted(l) || len(slices.Compact(slices.Clone(l))) != len(l) {
							return desc, fmt.Errorf("list %v not strictly ascending", l)
						}
						for _, id := range l {
							if id != "" && seen[id] && !slices.Contains(res.Invalid, id) {
								return desc, fmt.Errorf("%q listed twice", id)
							}
							seen[id] = true
						}
					}
					return desc, nil
				}},
			},
		}, lawtest.WithMinSteps(500))
	})

	t.Run("Wired", func(t *testing.T) {
		r := rand.New(rand.NewSource(13))
		for i := range 200 {
			cfg := DefaultConfig()
			cfg.SourceRanks = lawRanks()
			cfg.Fade.ForgetBelow = lawtest.Pick(r, []float64{0, 0.5, 1})
			cfg.Fade.DefaultHalfLife = 0
			cfg.Fade.HalfLives = map[string]int64{}
			for _, src := range lawSources {
				if lawtest.Chance(r, 0.5) {
					cfg.Fade.HalfLives[src] = 0
				}
			}
			positive := lawtest.Chance(r, 0.5)
			switch {
			case positive && lawtest.Chance(r, 0.5):
				cfg.Fade.DefaultHalfLife = int64(1 + r.Intn(9))
			case positive:
				cfg.Fade.HalfLives["never-used"] = int64(1 + r.Intn(9))
			}
			opts := []Option{}
			if lawtest.Chance(r, 0.5) {
				opts = append(opts, WithFader(nil)) // nil is ignored
			}
			s := mustStore(t, cfg, opts...)
			live := 0
			for range r.Intn(8) {
				f := lawFact(r)
				if _, err := s.Add(f); err != nil {
					t.Fatal(err)
				}
			}
			for _, f := range s.All() {
				if !lawExpired(f, 5) {
					live++
				}
			}
			before := lawCopyFacts(s.All())
			res := s.Fade(5)
			if res.Wired != positive {
				t.Fatalf("case %d: Wired = %v with positive half-life = %v", i, res.Wired, positive)
			}
			if !positive {
				if !lawSameFacts(s.All(), before) || res.Examined != 0 || res.Size != s.Len() ||
					len(res.Changed)+len(res.Forgotten)+len(res.Invalid) != 0 {
					t.Fatalf("case %d: an unwired Fade did something: %+v", i, res)
				}
			} else if res.Examined != live {
				t.Fatalf("case %d: Examined %d, want %d unexpired", i, res.Examined, live)
			}
		}
	})
}

// ------------------------------------------------------------------------ L14

func TestLaw_L14_PerSourceHalfLife(t *testing.T) {
	r := rand.New(rand.NewSource(14))
	for i := range 200 {
		dflt := int64(r.Intn(40))
		ha := int64(1 + r.Intn(40))
		cfg := DefaultConfig()
		cfg.Fade.DefaultHalfLife = dflt
		cfg.Fade.HalfLives = map[string]int64{"a": ha, "b": 0}
		s := mustStore(t, cfg)
		// The caller rewrites the map after NewStore; the store must not notice.
		cfg.Fade.HalfLives["a"], cfg.Fade.HalfLives["c"] = 1, 1
		delete(cfg.Fade.HalfLives, "b")
		c0 := 0.2 + 0.8*r.Float64()
		for _, src := range []string{"a", "b", "c"} {
			s.Add(Fact{ID: src, Type: "t", Source: src, Confidence: c0})
		}
		el := Tick(1 + r.Intn(80))
		s.Fade(el)
		conf := func(id string) float64 { f, _ := s.Get(id); return f.Confidence }
		if got, want := conf("a"), c0*math.Pow(0.5, float64(el)/float64(ha)); math.Abs(got-want) > 1e-12 {
			t.Fatalf("case %d: source a (half-life %d) = %v, want %v", i, ha, got, want)
		}
		if got := conf("b"); got != c0 { // an explicit 0 beats a positive default
			t.Fatalf("case %d: source b has half-life 0 and default %d, but faded %v -> %v", i, dflt, c0, got)
		}
		want := c0
		if dflt > 0 {
			want = c0 * math.Pow(0.5, float64(el)/float64(dflt))
		}
		if got := conf("c"); math.Abs(got-want) > 1e-12 {
			t.Fatalf("case %d: default half-life %d gave %v, want %v", i, dflt, got, want)
		}
	}
	t.Run("override changes behaviour", func(t *testing.T) {
		faded := func(hl map[string]int64, dflt int64) float64 {
			cfg := DefaultConfig()
			cfg.Fade = FadeConfig{HalfLives: hl, DefaultHalfLife: dflt}
			s := mustStore(t, cfg)
			s.Add(Fact{ID: "x", Type: "t", Source: "a", Confidence: 0.8})
			s.Fade(10)
			f, _ := s.Get("x")
			return f.Confidence
		}
		if a, b := faded(nil, 10), faded(map[string]int64{"a": 20}, 10); !(b > a) {
			t.Errorf("a longer per-source half-life must fade less: default %v, override %v", a, b)
		}
	})
}

// ------------------------------------------------------------------------ L15

func TestLaw_L15_ConfigValidate(t *testing.T) {
	inf, nan := math.Inf(1), math.NaN()
	t.Run("boundaries of the unit interval", func(t *testing.T) {
		for _, field := range []string{"query_floor", "forget_below"} {
			set := func(c *Config, v float64) {
				if field == "query_floor" {
					c.QueryFloor = v
				} else {
					c.Fade.ForgetBelow = v
				}
			}
			for _, v := range []float64{0, 1, 0.5, math.SmallestNonzeroFloat64, math.Nextafter(1, 0)} {
				c := DefaultConfig()
				set(&c, v)
				if err := c.Validate(); err != nil {
					t.Errorf("%s %v rejected: %v", field, v, err)
				}
			}
			for _, v := range []float64{math.Nextafter(0, -1), math.Nextafter(1, 2), -1, 2, nan, inf, -inf} {
				c := DefaultConfig()
				set(&c, v)
				if err := c.Validate(); !errors.Is(err, ErrInvalidConfig) {
					t.Errorf("%s %v accepted: %v", field, v, err)
				}
			}
		}
	})
	t.Run("integer bounds", func(t *testing.T) {
		mutations := []struct {
			name string
			ok   []func(*Config)
			bad  []func(*Config)
		}{
			{"max_facts", []func(*Config){func(c *Config) { c.MaxFacts = 0 }, func(c *Config) { c.MaxFacts = 1 }},
				[]func(*Config){func(c *Config) { c.MaxFacts = -1 }, func(c *Config) { c.MaxFacts = math.MinInt }}},
			{"default_half_life", []func(*Config){func(c *Config) { c.Fade.DefaultHalfLife = 0 }, func(c *Config) { c.Fade.DefaultHalfLife = math.MaxInt64 }},
				[]func(*Config){func(c *Config) { c.Fade.DefaultHalfLife = -1 }, func(c *Config) { c.Fade.DefaultHalfLife = math.MinInt64 }}},
			{"half_lives", []func(*Config){func(c *Config) { c.Fade.HalfLives["a"] = 0 }, func(c *Config) { c.Fade.HalfLives["a"] = 1 }},
				[]func(*Config){func(c *Config) { c.Fade.HalfLives["a"] = -1 }, func(c *Config) { c.Fade.HalfLives[""] = 1 }}},
			{"source_ranks", []func(*Config){func(c *Config) { c.SourceRanks["a"] = -5 }, func(c *Config) { c.UnrankedRank = -3 }},
				[]func(*Config){func(c *Config) { c.SourceRanks[""] = 1 }}},
		}
		for _, m := range mutations {
			for i, f := range m.ok {
				c := DefaultConfig()
				f(&c)
				if err := c.Validate(); err != nil {
					t.Errorf("%s ok[%d] rejected: %v", m.name, i, err)
				}
			}
			for i, f := range m.bad {
				c := DefaultConfig()
				f(&c)
				if err := c.Validate(); !errors.Is(err, ErrInvalidConfig) {
					t.Errorf("%s bad[%d] accepted", m.name, i)
				}
			}
		}
	})
	t.Run("reports every problem and every error wraps the sentinel", func(t *testing.T) {
		problems := []func(*Config){
			func(c *Config) { c.QueryFloor = 2 },
			func(c *Config) { c.MaxFacts = -1 },
			func(c *Config) { c.SourceRanks[""] = 1 },
			func(c *Config) { c.Fade.HalfLives[""] = 1 },
			func(c *Config) { c.Fade.HalfLives["neg"] = -1 },
			func(c *Config) { c.Fade.DefaultHalfLife = -1 },
			func(c *Config) { c.Fade.ForgetBelow = nan },
		}
		for mask := 0; mask < 1<<len(problems); mask++ {
			c := DefaultConfig()
			want := 0
			for i, p := range problems {
				if mask&(1<<i) != 0 {
					p(&c)
					want++
				}
			}
			err := c.Validate()
			if want == 0 {
				if err != nil {
					t.Fatalf("mask %b: %v", mask, err)
				}
				continue
			}
			joined, ok := err.(interface{ Unwrap() []error })
			if !ok && want > 1 {
				t.Fatalf("mask %b: %d problems but the error does not join: %v", mask, want, err)
			}
			n := 1
			if ok {
				n = len(joined.Unwrap())
				for _, e := range joined.Unwrap() {
					if !errors.Is(e, ErrInvalidConfig) {
						t.Fatalf("mask %b: part %v does not wrap ErrInvalidConfig", mask, e)
					}
				}
			}
			if n != want || !errors.Is(err, ErrInvalidConfig) {
				t.Fatalf("mask %b: %d errors, want %d: %v", mask, n, want, err)
			}
			if st, e := NewStore(c); st != nil || !errors.Is(e, ErrInvalidConfig) {
				t.Fatalf("mask %b: NewStore accepted an invalid config", mask)
			}
		}
	})
	t.Run("zero and default configs are valid", func(t *testing.T) {
		if err := (Config{}).Validate(); err != nil {
			t.Error(err)
		}
		if err := DefaultConfig().Validate(); err != nil {
			t.Error(err)
		}
	})
	t.Run("DefaultConfig is fresh on every call", func(t *testing.T) {
		a := DefaultConfig()
		a.SourceRanks["observed"] = 99
		a.SourceRanks["new"] = 1
		a.Fade.HalfLives["x"] = 5
		b := DefaultConfig()
		if b.SourceRanks["observed"] != 3 || len(b.SourceRanks) != 3 || len(b.Fade.HalfLives) != 0 {
			t.Errorf("a mutation of one DefaultConfig leaked into the next: %+v", b)
		}
	})
}

// ------------------------------------------------------------------------ L16

type lawL16 struct {
	s      *Store
	rng    *rand.Rand
	reads  []time.Time // every reading of the clock, in order
	log    []string    // hook and duration events in order
	durs   []time.Duration
	hasClk bool
}

func TestLaw_L16_OnDuration(t *testing.T) {
	sawBackwards := false
	for _, withClock := range []bool{true, false} {
		t.Run(fmt.Sprintf("clock=%v", withClock), func(t *testing.T) {
			lawtest.Run(t, lawtest.Law[*lawL16]{
				Name: "L16 OnDuration fires only with a clock, never negative, after the operation's own hook",
				Setup: func(r *rand.Rand) *lawL16 {
					w := &lawL16{rng: rand.New(rand.NewSource(r.Int63())), hasClk: withClock}
					var cur time.Time
					opts := []Option{WithHooks(Hooks{
						OnFade:     func(FadeResult) { w.log = append(w.log, "OnFade") },
						OnPrune:    func(PruneResult) { w.log = append(w.log, "OnPrune") },
						OnAdd:      func(Fact, AddResult) { w.log = append(w.log, "OnAdd") },
						OnDuration: func(op string, d time.Duration) { w.log = append(w.log, "dur:"+op); w.durs = append(w.durs, d) },
					})}
					if withClock {
						opts = append(opts, WithClock(func() time.Time {
							cur = cur.Add(time.Duration(w.rng.Intn(7)-3) * time.Millisecond) // goes backwards too
							w.reads = append(w.reads, cur)
							return cur
						}))
					}
					cfg := lawConfig(r)
					cfg.Fade.DefaultHalfLife = 3
					w.s = mustStore(t, cfg, opts...)
					return w
				},
				Actions: []lawtest.Action[*lawL16]{
					{Name: "add", Weight: 4, Run: func(w *lawL16, r *rand.Rand) (string, error) {
						n := len(w.reads)
						_, err := w.s.Add(lawFact(r))
						if len(w.reads) != n {
							return "Add", errors.New("Add read the clock")
						}
						return "Add", err
					}},
					{Name: "timed", Weight: 6, Run: func(w *lawL16, r *rand.Rand) (string, error) {
						op := []string{OpFind, OpFade, OpPrune}[r.Intn(3)]
						w.log, w.durs = nil, nil
						n := len(w.reads)
						switch op {
						case OpFind:
							w.s.Find(Query{}, Tick(r.Intn(10)))
						case OpFade:
							w.s.Fade(Tick(r.Intn(10)))
						case OpPrune:
							w.s.Prune(Tick(r.Intn(10)))
						}
						if !w.hasClk {
							if len(w.reads) != 0 || len(w.durs) != 0 {
								return op, errors.New("OnDuration fired or the clock was read without WithClock")
							}
							return op, nil
						}
						if len(w.reads)-n != 2 || len(w.durs) != 1 {
							return op, fmt.Errorf("%d clock reads and %d durations for one %s", len(w.reads)-n, len(w.durs), op)
						}
						d := w.reads[len(w.reads)-1].Sub(w.reads[n])
						sawBackwards = sawBackwards || d < 0
						if want := max(d, 0); w.durs[0] != want || w.durs[0] < 0 {
							return op, fmt.Errorf("duration %v, want %v (raw %v)", w.durs[0], want, d)
						}
						wantLog := []string{"dur:" + op}
						if op != OpFind {
							wantLog = []string{"On" + strings.ToUpper(op[:1]) + op[1:], "dur:" + op}
						}
						if !slices.Equal(w.log, wantLog) {
							return op, fmt.Errorf("event order %v, want %v", w.log, wantLog)
						}
						return op, nil
					}},
					{Name: "reads", Weight: 2, Run: func(w *lawL16, r *rand.Rand) (string, error) {
						n := len(w.reads)
						w.s.Get("k")
						w.s.All()
						w.s.Len()
						if len(w.reads) != n {
							return "reads", errors.New("Get/All/Len read the clock")
						}
						return "Get/All/Len", nil
					}},
				},
			}, lawtest.WithMinSteps(1000))
		})
	}
	if !sawBackwards {
		t.Error("vacuous: the clock never went backwards")
	}
}

// A NaN floor used to match every fact because the floor was tested with "<".
func TestRegression_NaNFloorMatchesNothing(t *testing.T) {
	s := mustStore(t, DefaultConfig())
	s.Add(Fact{Type: "t", Source: "observed", Confidence: 0.9})
	nan := math.NaN()
	if got := s.Find(Query{MinConfidence: &nan}, 0); len(got) != 0 {
		t.Errorf("a NaN floor returned %d facts, want none", len(got))
	}
}

// X2: a stored copy that has expired at the incoming Observed tick never blocks
// a live incoming copy, whatever the merge policy would say. Every other case
// goes to the policy.
func TestLaw_X2_LapsedCopyIsReplaced(t *testing.T) {
	ptr := func(v Tick) *Tick { return &v }
	cases := []struct {
		name         string
		existingExp  *Tick
		incomingExp  *Tick
		observed     Tick
		incomingConf float64
		want         Outcome
	}{
		{"lapsed copy, live incoming, equal confidence", ptr(5), nil, 5, 0.5, Replaced},
		{"lapsed copy, live incoming, lower confidence", ptr(5), ptr(9), 6, 0.1, Replaced},
		{"copy expires after the incoming tick", ptr(6), nil, 5, 0.5, Rejected},
		{"lapsed copy, incoming already expired", ptr(5), ptr(5), 5, 0.9, Rejected},
		{"no expiry on the stored copy", nil, nil, 9, 0.5, Rejected},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := mustStore(t, DefaultConfig())
			if _, err := s.Add(Fact{ID: "x", Type: "t", Source: "observed", Confidence: 0.5, Expiry: c.existingExp}); err != nil {
				t.Fatal(err)
			}
			res, err := s.Add(Fact{ID: "x", Type: "t", Source: "relayed", Confidence: c.incomingConf, Observed: c.observed, Expiry: c.incomingExp})
			if err != nil {
				t.Fatal(err)
			}
			if res.Outcome != c.want {
				t.Errorf("outcome %v, want %v", res.Outcome, c.want)
			}
		})
	}
	t.Run("a mismatched identity still changes nothing", func(t *testing.T) {
		s := mustStore(t, DefaultConfig())
		s.Add(Fact{ID: "x", Type: "t", Subject: "a", Source: "observed", Confidence: 0.5, Expiry: ptr(1)})
		if _, err := s.Add(Fact{ID: "x", Type: "t", Subject: "b", Source: "observed", Confidence: 0.5, Observed: 5}); !errors.Is(err, ErrIdentityMismatch) {
			t.Fatalf("err %v, want ErrIdentityMismatch", err)
		}
		if f, _ := s.Get("x"); f.Subject != "a" {
			t.Errorf("stored subject changed to %q", f.Subject)
		}
	})
}

// H7b: the facts handed to OnAdd and OnAddError are copies. A hook that
// mutates its argument, its Premises or its Expiry pointer changes neither the
// store nor the caller's own fact, and a second hook sees the original values.
func TestLaw_H7_HookArgumentsAreCopies(t *testing.T) {
	exp := Tick(50)
	in := Fact{Type: "seen", Subject: "s", Confidence: 0.6, Source: "observed", Expiry: &exp, Prov: Provenance{Premises: []string{"p1", "p2"}}}
	var second Fact
	store, err := NewStore(DefaultConfig(),
		WithHooks(Hooks{OnAdd: func(f Fact, _ AddResult) {
			f.Prov.Premises[0] = "mutated"
			*f.Expiry = 1
			f.Confidence = 0.01
		}}),
		WithHooks(Hooks{OnAdd: func(f Fact, _ AddResult) { second = f }}),
	)
	if err != nil {
		t.Fatal(err)
	}
	res, err := store.Add(in)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := store.Get(res.ID)
	if got.Prov.Premises[0] != "p1" || *got.Expiry != 50 || got.Confidence != 0.6 {
		t.Errorf("an OnAdd hook mutated the stored fact: %+v", got)
	}
	if second.Prov.Premises[0] != "p1" || *second.Expiry != 50 || second.Confidence != 0.6 {
		t.Errorf("a later OnAdd hook saw the first hook's mutation: %+v", second)
	}

	bad := Fact{Type: "", Source: "observed", Confidence: 0.5, Expiry: &exp, Prov: Provenance{Premises: []string{"q"}}}
	bs, err := NewStore(DefaultConfig(), WithHooks(Hooks{OnAddError: func(f Fact, _ string, _ error) {
		f.Prov.Premises[0] = "mutated"
		*f.Expiry = 1
	}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := bs.Add(bad); !errors.Is(err, ErrInvalidFact) {
		t.Fatalf("want ErrInvalidFact, got %v", err)
	}
	if bad.Prov.Premises[0] != "q" || *bad.Expiry != 50 {
		t.Errorf("an OnAddError hook mutated the caller's fact: %+v", bad)
	}
}
