package rumourprom_test

// Shared scenario for the adapter laws: a world of real stores, a spreader,
// inference engines and a rules registry, driven by random operations. The
// world keeps its own tally of what every operation did, taken from the core's
// return values and from a second observer, never from the adapter, so a law
// can compare the adapter's series with it. The same file, apart from the
// package clause, is used by both adapter modules.

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Whealinghold/rumour_mill/infer"
	"github.com/Whealinghold/rumour_mill/internal/lawtest"
	"github.com/Whealinghold/rumour_mill/knowledge"
	"github.com/Whealinghold/rumour_mill/rules"
	"github.com/Whealinghold/rumour_mill/spread"
)

// ---- series keys and snapshots ------------------------------------------

// lawSeries is one exported series under its Prometheus name. Histograms are
// flattened to a "_count" and a "_sum" series whose name is the base name.
type lawSeries struct {
	name   string
	labels map[string]string
	v      float64
}

type lawSnapshot map[string]lawSeries

func lawKey(name string, labels map[string]string) string {
	if len(labels) == 0 {
		return name
	}
	parts := make([]string, 0, len(labels))
	for k, v := range labels {
		parts = append(parts, k+"="+strconv.Quote(v))
	}
	sort.Strings(parts)
	return name + "{" + strings.Join(parts, ",") + "}"
}

// lawK builds a series key from alternating label names and values.
func lawK(name string, kv ...string) string {
	labels := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		labels[kv[i]] = kv[i+1]
	}
	return lawKey(name, labels)
}

func lawIsGauge(name string) bool {
	return name == "rumour_store_size" || name == "rumour_rules_registered"
}

// ---- the tally ------------------------------------------------------------

// lawTally is the independent record of what the core did. cov is shared
// between the worlds of one law and records every series that ever became
// non-zero, so a law can prove its generator reached each one.
type lawTally struct {
	v   map[string]float64
	cov map[string]bool
}

func (t *lawTally) add(name string, n float64, kv ...string) {
	k := lawK(name, kv...)
	t.v[k] += n
	if n != 0 && t.cov != nil {
		t.cov[k] = true
	}
}

func (t *lawTally) observe(name string, x float64, kv ...string) {
	t.add(name+"_count", 1, kv...)
	t.add(name+"_sum", x, kv...)
}

// ---- clocks ---------------------------------------------------------------

var lawDurations = []time.Duration{-2 * time.Millisecond, 0, time.Millisecond, 7 * time.Millisecond, 250 * time.Millisecond}

// lawClock serves reads in start/end pairs: a component that times an
// operation reads it twice, and the second read is a random delta (possibly
// negative) after the first.
type lawClock struct {
	r     *rand.Rand
	base  time.Time
	reads int
	last  time.Duration
}

func (c *lawClock) now() time.Time {
	c.reads++
	if c.reads%2 == 1 {
		c.base = c.base.Add(time.Hour)
		return c.base
	}
	c.last = lawDurations[c.r.Intn(len(lawDurations))]
	return c.base.Add(c.last)
}

// ---- wiring ---------------------------------------------------------------

// lawWiring is what each adapter module supplies: its options and a scraper.
type lawWiring struct {
	spread  spread.Option
	infer   infer.Option
	store   knowledge.Option
	observe func(*rules.Registry[int])
	kinds   []string // as passed to WithSourceKinds
	scrape  func() lawSnapshot
}

// ---- helpers --------------------------------------------------------------

func lawHash(s string) int {
	h := 0
	for i := 0; i < len(s); i++ {
		h = h*31 + int(s[i])
	}
	return h & 0x7fffffff
}

func lawOutcome(o knowledge.Outcome) string {
	switch o {
	case knowledge.Inserted:
		return "inserted"
	case knowledge.Replaced:
		return "replaced"
	}
	return "rejected"
}

type lawPerson struct {
	id string
	kb *knowledge.Store
}

func (p *lawPerson) ID() string                  { return p.id }
func (p *lawPerson) Knowledge() *knowledge.Store { return p.kb }

// lawStranger is a Holder that is not a *lawPerson, so the Typed filter
// counts it as a holder type mismatch.
type lawStranger struct{ lawPerson }

var errLawBoom = errors.New("boom")

// ---- the world ------------------------------------------------------------

type lawWorld struct {
	wire *lawWiring
	kset map[string]bool
	tal  *lawTally

	stores  []*knowledge.Store
	clock0  *lawClock // times store 0 only; nil when unwired
	holders []spread.Holder
	scfg    spread.Config
	sp      *spread.Spreader
	spClock *lawClock
	engines []*infer.Engine
	enClock *lawClock
	reg     *rules.Registry[int]
	regClk  *lawClock
	layers  []string

	now     knowledge.Tick
	touched int // index of the store whose size the adapter last observed
	sizeMax int
	prev    map[string]float64
	bad     error
}

var lawLayerScopes = map[string]func(int) []string{
	"world": nil,
	"group": func(c int) []string {
		if c%3 == 0 {
			return nil
		}
		return []string{"g" + strconv.Itoa(c%3)}
	},
	"self": func(c int) []string { return []string{"g0", "g" + strconv.Itoa(1+c%2)} },
}

var (
	lawLayerNames = []string{"world", "group", "self"}
	lawTypes      = []string{"a", "b", "c", "notice"}
	lawSubjects   = []string{"s1", "s2", "s3", ""}
	lawSources    = []string{"observed", "relayed", "derived", "heard", "rumour", "other"}
	lawFactIDs    = []string{"f0", "f1", "f2", "inferred:r1:s1", "inferred:r2:s1", "inferred:r3:s2"}
	lawEvents     = []string{"ping", "pong", "none"}
	lawRuleIDs    = []string{"r0", "r1", "r2", "r3", "r4"}
)

func lawPick[T any](r *rand.Rand, xs []T) T { return xs[r.Intn(len(xs))] }

// newLawWorld builds a world from r. mk, when not nil, builds the adapter
// wiring for the source kinds the world chose; nil builds an unwired twin that
// draws exactly the same randomness.
func newLawWorld(r *rand.Rand, mk func(kinds []string) *lawWiring, cov map[string]bool) *lawWorld {
	w := &lawWorld{tal: &lawTally{v: map[string]float64{}, cov: cov}, now: 10, prev: map[string]float64{}}
	var kinds []string
	for _, k := range []string{"observed", "relayed", "derived", "heard", "other", "observed"} {
		if lawtest.Chance(r, 0.4) {
			kinds = append(kinds, k)
		}
	}
	if mk != nil {
		w.wire = mk(kinds)
	}
	w.kset = map[string]bool{}
	for _, k := range kinds {
		w.kset[k] = true
	}
	newClock := func() *lawClock {
		c := &lawClock{r: rand.New(rand.NewSource(r.Int63())), base: time.Unix(0, 0)}
		if w.wire == nil {
			return nil
		}
		return c
	}
	w.clock0, w.spClock, w.enClock, w.regClk = newClock(), newClock(), newClock(), newClock()
	clockOpt := func(c *lawClock) func() time.Time {
		if c == nil {
			return nil
		}
		return c.now
	}

	// Stores: 0 is timed with a built-in fader, 1 has no fader, 2 a custom one.
	for i := 0; i < 3; i++ {
		cfg := knowledge.DefaultConfig()
		cfg.MaxFacts = lawPick(r, []int{0, 0, 3, 5})
		opts := []knowledge.Option{}
		if w.wire != nil {
			opts = append(opts, w.wire.store)
		}
		idx := i
		opts = append(opts, knowledge.WithHooks(knowledge.Hooks{
			OnAdd: func(f knowledge.Fact, res knowledge.AddResult) {
				w.tal.add("rumour_fact_adds_total", 1, "outcome", lawOutcome(res.Outcome), "source", w.src(f.Source))
				w.tal.add("rumour_fact_evictions_total", float64(len(res.Evicted)))
				w.touch(idx, res.Size)
			},
			OnAddError: func(_ knowledge.Fact, _ string, err error) {
				reason := "invalid"
				if errors.Is(err, knowledge.ErrIdentityMismatch) {
					reason = "identity_mismatch"
				}
				w.tal.add("rumour_fact_add_errors_total", 1, "reason", reason)
			},
		}))
		switch i {
		case 0:
			cfg.Fade.DefaultHalfLife = int64(lawPick(r, []int{0, 3, 8}))
			cfg.Fade.ForgetBelow = lawPick(r, []float64{0, 0.3})
			if c := clockOpt(w.clock0); c != nil {
				opts = append(opts, knowledge.WithClock(c))
			}
		case 2:
			opts = append(opts, knowledge.WithFader(func(f knowledge.Fact, _, _ knowledge.Tick) (float64, bool) {
				switch h := lawHash(f.ID); {
				case h%4 == 0:
					return math.NaN(), false
				case h%7 == 0:
					return 0.5, true
				}
				return f.Confidence * 0.8, false
			}))
		}
		kb, err := knowledge.NewStore(cfg, opts...)
		if err != nil {
			panic(err)
		}
		w.stores = append(w.stores, kb)
	}
	w.holders = []spread.Holder{nil,
		&lawPerson{"p0", w.stores[0]}, &lawPerson{"p1", w.stores[1]}, &lawPerson{"p2", w.stores[2]},
		&lawPerson{"p3", nil}, &lawStranger{lawPerson{"str", w.stores[1]}}}

	// Spreader.
	w.scfg = spread.DefaultConfig()
	w.scfg.DecayFactor = lawPick(r, []float64{1, 0.9, 0.5, 0.25})
	w.scfg.MinConfidence = lawPick(r, []float64{0, 0.2, 0.5})
	w.scfg.MinSourceConfidence = lawPick(r, []float64{0, 0.3, 0.6})
	w.scfg.MaxHops = lawPick(r, []int{0, 1, 2, 3})
	w.scfg.ReceivedKind = lawPick(r, []string{"relayed", "heard"})
	w.scfg.SkipBackToSource = lawtest.Chance(r, 0.6)
	sopts := []spread.Option{spread.WithFilter(spread.Typed(func(e spread.TypedEncounter[*lawPerson]) bool {
		return lawHash(e.Teller.id+e.Listener.id+e.Fact.ID)%4 != 0
	}))}
	if w.wire != nil {
		sopts = append(sopts, w.wire.spread)
		sopts = append(sopts, spread.WithClock(w.spClock.now))
	}
	sp, err := spread.New(w.scfg, sopts...)
	if err != nil {
		panic(err)
	}
	if lawtest.Chance(r, 0.6) {
		sp.Transform = func(e spread.Encounter, d knowledge.Fact) knowledge.Fact {
			switch lawHash(d.ID+e.Listener.ID()) % 5 {
			case 0:
				d.Confidence = math.NaN()
			case 1:
				d.Confidence = 0.01
			case 2:
				d.Confidence *= 3
			}
			return d
		}
	}
	w.sp = sp

	// Inference: a chain a -> b -> c -> d over MaxPasses passes, and an engine
	// whose product has an invalid type, so Run returns store errors.
	f05 := 0.05
	icfg := infer.DefaultConfig()
	icfg.MaxPasses = lawPick(r, []int{1, 2, 3, 4})
	good := []infer.Rule{
		{ID: "r1", Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "b"}, Confidence: 0.6},
		{ID: "r2", Requires: []infer.Requirement{{Type: "b", MinConfidence: &f05}}, Produces: infer.Product{Type: "c", TTL: 4}, Confidence: 0.5},
		{ID: "r3", Requires: []infer.Requirement{{Type: "c", MinConfidence: &f05}}, Produces: infer.Product{Type: "d", Subject: "s2"}, Confidence: 0.4},
	}
	bad := []infer.Rule{{ID: "bad", Requires: []infer.Requirement{{Type: "a"}}, Produces: infer.Product{Type: "x\x1fy"}, Confidence: 0.5}}
	for _, rs := range [][]infer.Rule{good, bad} {
		var io []infer.Option
		if w.wire != nil {
			io = append(io, w.wire.infer, infer.WithClock(w.enClock.now))
		}
		c := icfg
		if len(rs) == 1 {
			c.MaxPasses = 2
		}
		e, err := infer.New(c, rs, io...)
		if err != nil {
			panic(err)
		}
		w.engines = append(w.engines, e)
	}

	// Rules.
	rcfg := rules.DefaultConfig()
	if lawtest.Chance(r, 0.4) {
		rcfg.OnActionError = rules.StopOnError
	}
	var layers []rules.Layer[int]
	for _, n := range lawLayerNames {
		layers = append(layers, rules.Layer[int]{Name: n, Scopes: lawLayerScopes[n]})
	}
	reg, err := rules.NewRegistry(rcfg, layers...)
	if err != nil {
		panic(err)
	}
	w.reg, w.layers = reg, reg.Layers()
	if w.wire != nil {
		reg.SetClock(w.regClk.now)
		w.wire.observe(reg)
	}
	return w
}

func (w *lawWorld) src(s string) string {
	if s != "" && w.kset[s] {
		return s
	}
	return "other"
}

func (w *lawWorld) touch(store, size int) {
	w.touched = store
	w.tal.v["rumour_store_size"] = float64(size)
	if size > w.sizeMax {
		w.sizeMax = size
		w.tal.v["rumour_store_size_max"] = float64(size)
	}
}

// timed runs f and, if it read clock c, records the duration it must have
// reported.
func (w *lawWorld) timed(c *lawClock, op string, f func()) {
	if c == nil {
		f()
		return
	}
	before := c.reads
	f()
	switch c.reads - before {
	case 0:
	case 2:
		w.tal.observe("rumour_operation_duration_seconds", max(c.last, 0).Seconds(), "op", op)
	default:
		w.bad = fmt.Errorf("op %s read the clock %d times, want 0 or 2", op, c.reads-before)
	}
}

// ---- random inputs --------------------------------------------------------

func (w *lawWorld) fact(r *rand.Rand) knowledge.Fact {
	f := knowledge.Fact{
		Type:       lawPick(r, lawTypes),
		Subject:    lawPick(r, lawSubjects),
		Source:     lawPick(r, lawSources),
		Confidence: lawPick(r, []float64{0, 0.2, 0.3, 0.5, 0.7, 0.9, 0.9, 1, 1, 1, 1.5, -1}),
		Private:    lawtest.Chance(r, 0.08),
		Observed:   w.now - knowledge.Tick(r.Intn(4)),
		Prov:       knowledge.Provenance{From: lawPick(r, []string{"", "p0", "p1", "p2"}), Hops: r.Intn(4)},
	}
	if lawtest.Chance(r, 0.4) {
		// An ID has one identity unless the generator deliberately reuses it for
		// another claim, which is what makes identity mismatches happen.
		f.ID = lawPick(r, lawFactIDs)
		h := lawHash(f.ID)
		f.Type, f.Subject = lawTypes[h%3], lawSubjects[h%3]
		if strings.HasPrefix(f.ID, "inferred:") {
			f.Type, f.Subject = map[string]string{"inferred:r1:s1": "b", "inferred:r2:s1": "c", "inferred:r3:s2": "d"}[f.ID], f.ID[len(f.ID)-2:]
		}
		if lawtest.Chance(r, 0.35) {
			f.Type, f.Subject = lawPick(r, lawTypes), lawPick(r, lawSubjects)
		}
	}
	switch {
	case lawtest.Chance(r, 0.08):
		f.Confidence = math.NaN()
	case lawtest.Chance(r, 0.06):
		f.Type = ""
	case lawtest.Chance(r, 0.05):
		f.Source = ""
	case lawtest.Chance(r, 0.04):
		f.Subject = "bad\x1fsubject"
	}
	if lawtest.Chance(r, 0.2) {
		exp := w.now + knowledge.Tick(r.Intn(9)-2) // includes exactly now
		f.Expiry = &exp
	}
	return f
}

func (w *lawWorld) query(r *rand.Rand) knowledge.Query {
	q := knowledge.Query{Type: lawPick(r, append([]string{""}, lawTypes...)), Subject: lawPick(r, lawSubjects)}
	if lawtest.Chance(r, 0.3) {
		q.Sources = []string{lawPick(r, lawSources)}
	}
	if lawtest.Chance(r, 0.3) {
		c := lawPick(r, []float64{0, 0.5, 1})
		q.MinConfidence = &c
	}
	return q
}

// dump renders the observable state of the world, for comparing twins.
func (w *lawWorld) dump() string {
	var b strings.Builder
	for i, s := range w.stores {
		b.WriteString(fmt.Sprintf("store %d %s\n", i, lawFacts(s.All())))
	}
	for _, l := range w.layers {
		b.WriteString(fmt.Sprintf("layer %s %d\n", l, w.reg.RuleCount(l)))
	}
	return b.String()
}

func lawFacts(fs []knowledge.Fact) string {
	var b strings.Builder
	for _, f := range fs {
		exp := "-"
		if f.Expiry != nil {
			exp = strconv.FormatInt(int64(*f.Expiry), 10)
		}
		fmt.Fprintf(&b, "[%s %s %s %s %v %s c=%v o=%d fa=%d x=%s p=%v %+v]", f.ID, f.Type, f.Subject, f.Discriminator, f.Payload, f.Source, f.Confidence, f.Observed, f.FadedAt, exp, f.Private, f.Prov)
	}
	return b.String()
}

// ---- operations -----------------------------------------------------------

// lawOp is one random operation. fn returns a description for the failure
// report and a rendering of everything the core returned, for twin comparison.
type lawOp struct {
	name   string
	weight int
	fn     func(w *lawWorld, r *rand.Rand) (desc, out string)
}

func lawOps() []lawOp {
	return []lawOp{
		{"add", 8, func(w *lawWorld, r *rand.Rand) (string, string) {
			i, f := r.Intn(len(w.stores)), w.fact(r)
			res, err := w.stores[i].Add(f)
			if err == nil {
				w.touched = i
			}
			return fmt.Sprintf("store[%d].Add(%s)", i, lawFacts([]knowledge.Fact{f})), fmt.Sprintf("%+v %v", res, err)
		}},
		{"seed", 5, (*lawWorld).opSeed},
		{"spread", 8, (*lawWorld).opSpread},
		{"fade", 2, func(w *lawWorld, r *rand.Rand) (string, string) {
			w.now += knowledge.Tick(r.Intn(6))
			i := r.Intn(len(w.stores))
			var res knowledge.FadeResult
			c := (*lawClock)(nil)
			if i == 0 {
				c = w.clock0
			}
			w.timed(c, "fade", func() { res = w.stores[i].Fade(w.now) })
			fader := "none"
			if res.Wired {
				fader = "wired"
			}
			w.tal.add("rumour_fade_runs_total", 1, "fader", fader)
			w.tal.add("rumour_fade_examined_total", float64(res.Examined))
			w.tal.add("rumour_fade_changed_total", float64(len(res.Changed)))
			w.tal.add("rumour_fade_forgotten_total", float64(len(res.Forgotten)))
			w.tal.add("rumour_fade_invalid_total", float64(len(res.Invalid)))
			w.touch(i, res.Size)
			return fmt.Sprintf("store[%d].Fade(%d)", i, w.now), fmt.Sprintf("%+v", res)
		}},
		{"prune", 2, func(w *lawWorld, r *rand.Rand) (string, string) {
			w.now += knowledge.Tick(r.Intn(6))
			i := r.Intn(len(w.stores))
			var n int
			c := (*lawClock)(nil)
			if i == 0 {
				c = w.clock0
			}
			w.timed(c, "prune", func() { n = w.stores[i].Prune(w.now) })
			w.tal.add("rumour_prune_runs_total", 1)
			w.tal.add("rumour_fact_pruned_total", float64(n))
			w.touch(i, w.stores[i].Len())
			return fmt.Sprintf("store[%d].Prune(%d)", i, w.now), strconv.Itoa(n)
		}},
		{"find", 2, func(w *lawWorld, r *rand.Rand) (string, string) {
			i, q := r.Intn(len(w.stores)), w.query(r)
			c := (*lawClock)(nil)
			if i == 0 {
				c = w.clock0
			}
			var got []knowledge.Fact
			w.timed(c, "store_find", func() { got = w.stores[i].Find(q, w.now) })
			return fmt.Sprintf("store[%d].Find(%+v)", i, q), lawFacts(got)
		}},
		{"infer", 3, func(w *lawWorld, r *rand.Rand) (string, string) {
			w.now += knowledge.Tick(r.Intn(3))
			e := r.Intn(len(w.engines))
			i := 1 + r.Intn(len(w.stores)-1) // never store 0: its clock counts only direct calls
			var st *knowledge.Store
			if !lawtest.Chance(r, 0.1) {
				st = w.stores[i]
			}
			var res infer.Result
			var err error
			w.timed(w.enClock, "infer_run", func() { res, err = w.engines[e].Run(st, w.now) })
			w.tal.add("rumour_infer_runs_total", 1)
			w.tal.add("rumour_infer_passes_total", float64(res.Passes))
			if res.Truncated {
				w.tal.add("rumour_infer_truncated_total", 1)
			}
			for _, d := range res.Derived {
				w.tal.add("rumour_infer_derived_total", 1, "outcome", lawOutcome(d.Outcome))
			}
			if err != nil {
				w.tal.add("rumour_infer_errors_total", 1)
			}
			return fmt.Sprintf("engines[%d].Run(store %d nil=%v, %d)", e, i, st == nil, w.now), fmt.Sprintf("%+v %v", res, err)
		}},
		{"register", 4, func(w *lawWorld, r *rand.Rand) (string, string) {
			layer, scope, id := lawPick(r, append([]string{"nowhere"}, lawLayerNames...)), "", lawPick(r, lawRuleIDs)
			if lawLayerScopes[layer] != nil || lawtest.Chance(r, 0.05) {
				scope = lawPick(r, []string{"g0", "g1", "g2"})
			}
			if lawtest.Chance(r, 0.04) {
				id = ""
			}
			rule := rules.Rule[int]{ID: id, Event: lawPick(r, lawEvents[:2]), Priority: r.Intn(3),
				Stop: lawPick(r, []rules.StopMode{"", "", "", rules.StopLayer, rules.StopAll})}
			switch r.Intn(4) {
			case 1:
				rule.When = func(c int) bool { return c%2 == 0 }
			case 2:
				rule.When = func(int) bool { return false }
			case 3:
				rule.When = func(c int) bool { return c%3 != 0 }
			}
			if r.Intn(4) == 0 {
				rule.Do = func(int) error { return errLawBoom }
			} else if r.Intn(2) == 0 {
				rule.Do = func(int) error { return nil }
			}
			if lawtest.Chance(r, 0.04) {
				rule.Stop = "bogus"
			}
			err := w.reg.Register(layer, scope, rule)
			res := "ok"
			switch {
			case err == nil:
			case errors.Is(err, rules.ErrDuplicateRule):
				res = "duplicate"
			case errors.Is(err, rules.ErrUnknownLayer):
				res = "unknown_layer"
			default:
				res = "invalid"
			}
			w.tal.add("rumour_rules_register_total", 1, "result", res)
			return fmt.Sprintf("Register(%q, %q, {%s %s stop=%q})", layer, scope, id, rule.Event, rule.Stop), res
		}},
		{"unregister", 4, func(w *lawWorld, r *rand.Rand) (string, string) {
			layer, id := lawPick(r, append([]string{"nowhere"}, lawLayerNames...)), lawPick(r, lawRuleIDs)
			scope := ""
			if lawLayerScopes[layer] != nil {
				scope = lawPick(r, []string{"g0", "g1", "g2"})
			}
			ok := w.reg.Unregister(layer, scope, id)
			res := "not_found"
			if ok {
				res = "removed"
			}
			w.tal.add("rumour_rules_unregister_total", 1, "result", res)
			return fmt.Sprintf("Unregister(%q, %q, %q)", layer, scope, id), res
		}},
		{"process", 6, func(w *lawWorld, r *rand.Rand) (string, string) {
			ctx, event := r.Intn(9), lawPick(r, lawEvents)
			var res rules.Result
			var err error
			w.timed(w.regClk, "rules_process", func() { res, err = w.reg.Process(ctx, event) })
			w.tal.add("rumour_rules_processed_total", 1)
			candidates := 0
			for _, l := range res.Layers {
				candidates += l.Candidates
				w.tal.add("rumour_rules_considered_total", float64(l.Candidates), "layer", l.Layer)
				w.tal.add("rumour_rules_skipped_total", float64(l.Skipped), "layer", l.Layer)
				w.tal.add("rumour_rules_action_errors_total", float64(l.Failed), "layer", l.Layer)
			}
			if candidates == 0 {
				w.tal.add("rumour_rules_unmatched_total", 1)
			}
			for _, f := range res.Fired {
				w.tal.add("rumour_rules_fired_total", 1, "layer", f.Layer)
			}
			switch res.Stopped {
			case rules.StopLayer:
				w.tal.add("rumour_rules_stopped_total", 1, "mode", "layer")
			case rules.StopAll:
				w.tal.add("rumour_rules_stopped_total", 1, "mode", "all")
			}
			if err != nil {
				w.tal.add("rumour_rules_errors_total", 1)
			}
			return fmt.Sprintf("Process(%d, %q)", ctx, event), fmt.Sprintf("%+v %v", res, err)
		}},
	}
}

// opSeed adds facts built to make the rarer paths happen: premises for the
// inference chain, low-ranked claims a derived fact can replace, the same claim
// held at two ranks (so deliveries replace or are rejected) and one ID held as
// two different claims (so a delivery fails).
func (w *lawWorld) opSeed(r *rand.Rand) (string, string) {
	a, b := r.Intn(len(w.stores)), r.Intn(len(w.stores))
	var fs []knowledge.Fact
	at := func(i int, f knowledge.Fact) {
		f.Observed = w.now
		if f.Confidence == 0 {
			f.Confidence = lawPick(r, []float64{0.4, 0.7, 1})
		}
		fs = append(fs, f)
		_, _ = w.stores[i].Add(f)
	}
	switch r.Intn(4) {
	case 0: // premise
		at(a, knowledge.Fact{Type: "a", Subject: lawPick(r, []string{"s1", "s2"}), Source: lawPick(r, []string{"observed", "heard"})})
	case 1: // a claim of the kind a derived fact would replace
		id := lawPick(r, []string{"inferred:r1:s1", "inferred:r2:s1", "inferred:r3:s2"})
		at(a, knowledge.Fact{ID: id, Type: map[string]string{"inferred:r1:s1": "b", "inferred:r2:s1": "c", "inferred:r3:s2": "d"}[id],
			Subject: id[len(id)-2:], Source: lawPick(r, []string{"heard", "rumour", "other"}), Confidence: 0.1 + 0.1*float64(r.Intn(4))})
	case 2: // one claim at two ranks
		id := lawPick(r, []string{"f0", "f1", "f2"})
		at(a, knowledge.Fact{ID: id, Type: "notice", Subject: "s1", Source: "observed", Confidence: 0.9})
		at(b, knowledge.Fact{ID: id, Type: "notice", Subject: "s1", Source: lawPick(r, []string{"heard", "derived"}), Confidence: 0.5})
	default: // one ID, two claims
		id := lawPick(r, []string{"f0", "f1", "f2"})
		at(a, knowledge.Fact{ID: id, Type: "notice", Subject: "s1", Source: "observed", Confidence: 0.9})
		at(b, knowledge.Fact{ID: id, Type: "notice", Subject: "s2", Source: "observed", Confidence: 0.9})
	}
	return fmt.Sprintf("seed(%s)", lawFacts(fs)), lawFacts(fs)
}

func (w *lawWorld) opSpread(r *rand.Rand) (string, string) {
	w.now += knowledge.Tick(r.Intn(3))
	teller := lawPick(r, w.holders)
	if lawtest.Chance(r, 0.7) {
		teller = lawPick(r, w.holders[1:4]) // usually a holder that can actually tell
	}
	var listeners []spread.Holder
	for n := r.Intn(5); n > 0; n-- {
		listeners = append(listeners, lawPick(r, w.holders))
	}
	desc := fmt.Sprintf("Spread(teller %s, %d listeners, %d)", lawName(teller), len(listeners), w.now)
	switch {
	case teller == nil:
		w.tal.add("rumour_spread_skipped_total", 1, "reason", "nil_teller")
	case teller.Knowledge() == nil:
		w.tal.add("rumour_spread_skipped_total", 1, "reason", "no_store")
	}
	var res spread.Result
	var err error
	w.timed(w.spClock, "spread", func() { res, err = w.sp.Spread(teller, listeners, w.now) })
	if teller == nil || teller.Knowledge() == nil {
		return desc, fmt.Sprintf("%+v %v", res, err)
	}
	t := w.tal
	t.add("rumour_spread_calls_total", 1)
	t.add("rumour_spread_offered_total", float64(res.Offered))
	t.add("rumour_holder_type_mismatch_total", float64(res.HolderMismatches))
	for _, tr := range res.Transfers {
		t.add("rumour_spread_deliveries_total", 1, "outcome", lawOutcome(tr.Outcome))
		if tr.Outcome != knowledge.Rejected {
			t.observe("rumour_spread_delivered_hops", float64(tr.Hops))
			t.observe("rumour_spread_delivered_confidence", tr.Confidence)
		}
	}
	d, wh, sk := res.Dropped, res.Withheld, res.SkippedListeners
	for reason, n := range map[string]int{"filtered": d.Filtered, "back_to_source": d.BackToSource,
		"below_min_confidence": d.BelowMinConfidence, "transform_dropped": d.TransformDropped} {
		t.add("rumour_spread_dropped_total", float64(n), "reason", reason)
	}
	for reason, n := range map[string]int{"private": wh.Private, "max_hops": wh.MaxHops,
		"below_source_confidence": wh.BelowSourceConfidence, "expired": wh.Expired} {
		t.add("rumour_spread_withheld_total", float64(n), "reason", reason)
	}
	t.add("rumour_spread_listeners_skipped_total", float64(sk.Nil), "reason", "nil_listener")
	t.add("rumour_spread_listeners_skipped_total", float64(sk.NoStore), "reason", "no_store")
	if err != nil {
		t.add("rumour_spread_errors_total", 1)
	}
	return desc, fmt.Sprintf("%+v %v", res, err)
}

func lawName(h spread.Holder) string {
	if h == nil {
		return "nil"
	}
	return h.ID()
}

// lawActions turns the operations into lawtest actions on one world.
func lawActions() []lawtest.Action[*lawWorld] {
	var out []lawtest.Action[*lawWorld]
	for _, op := range lawOps() {
		out = append(out, lawtest.Action[*lawWorld]{Name: op.name, Weight: op.weight,
			Run: func(w *lawWorld, r *rand.Rand) (string, error) {
				desc, _ := op.fn(w, r)
				return desc, nil
			}})
	}
	return out
}

// ---- checking the adapter against the tally -------------------------------

// invariant checks the adapter's series against the tally after every step.
func (w *lawWorld) invariant() error {
	if w.bad != nil {
		return w.bad
	}
	if w.wire == nil {
		return nil
	}
	got := w.wire.scrape()
	want := maps.Clone(w.tal.v)
	for _, l := range w.reg.Layers() {
		want[lawK("rumour_rules_registered", "layer", l)] = float64(w.reg.RuleCount(l))
	}
	var bad []string
	for key, s := range got {
		if err := w.inDomain(s); err != nil {
			bad = append(bad, err.Error())
			continue
		}
		wv := want[key]
		if !lawEq(key, s.v, wv) {
			bad = append(bad, fmt.Sprintf("%s = %v, tally says %v", key, s.v, wv))
		}
		if prev, ok := w.prev[key]; ok && !lawIsGauge(s.name) && s.v < prev {
			bad = append(bad, fmt.Sprintf("%s fell from %v to %v", key, prev, s.v))
		}
		w.prev[key] = s.v
	}
	for key, wv := range want {
		if _, ok := got[key]; !ok && wv != 0 {
			bad = append(bad, fmt.Sprintf("%s missing, tally says %v", key, wv))
		}
	}
	if len(bad) > 0 {
		sort.Strings(bad)
		return fmt.Errorf("%d series disagree with the tally: %s", len(bad), strings.Join(bad[:min(len(bad), 6)], "; "))
	}
	return nil
}

func lawEq(key string, got, want float64) bool {
	if strings.HasSuffix(strings.SplitN(key, "{", 2)[0], "_sum") {
		return math.Abs(got-want) <= 1e-9*math.Max(1, math.Abs(want))
	}
	return got == want
}

// lawReasons lists the reasons an Each-style enumerator reports.
func lawReasons(each func(func(string, int))) []string {
	var out []string
	each(func(reason string, _ int) { out = append(out, reason) })
	return out
}

// inDomain fails when a series carries a label value outside the closed set
// its metric is documented to have.
func (w *lawWorld) inDomain(s lawSeries) error {
	outcomes := []string{"inserted", "replaced", "rejected"}
	sources := append([]string{"other"}, w.wire.kinds...)
	dom := map[string][]string{
		"rumour_spread_deliveries_total|outcome":       outcomes,
		"rumour_fact_adds_total|outcome":               outcomes,
		"rumour_infer_derived_total|outcome":           {"inserted", "replaced"},
		"rumour_fact_adds_total|source":                sources,
		"rumour_spread_dropped_total|reason":           lawReasons(spread.Dropped{}.Each),
		"rumour_spread_withheld_total|reason":          lawReasons(spread.Withheld{}.Each),
		"rumour_spread_skipped_total|reason":           spread.SkipReasons(),
		"rumour_spread_listeners_skipped_total|reason": lawReasons(spread.SkippedListeners{}.Each),
		"rumour_fact_add_errors_total|reason":          knowledge.AddErrorReasons(),
		"rumour_fade_runs_total|fader":                 {"wired", "none"},
		"rumour_rules_stopped_total|mode":              {"layer", "all"},
		"rumour_rules_register_total|result":           {"ok", "duplicate", "invalid", "unknown_layer"},
		"rumour_rules_unregister_total|result":         {"removed", "not_found"},
		"rumour_operation_duration_seconds|op":         {"spread", "infer_run", "fade", "prune", "rules_process", "store_find"},
	}
	for _, m := range []string{"considered", "skipped", "fired", "action_errors"} {
		dom["rumour_rules_"+m+"_total|layer"] = w.layers
	}
	dom["rumour_rules_registered|layer"] = w.layers
	for label, v := range s.labels {
		allowed, ok := dom[s.name+"|"+label]
		if !ok {
			return fmt.Errorf("%s has an undocumented label %q", s.name, label)
		}
		if !slices.Contains(allowed, v) {
			return fmt.Errorf("%s label %s=%q is outside the closed set %v", s.name, label, v, allowed)
		}
	}
	return nil
}

// ---- the documented metric table ------------------------------------------

type lawSpecRow struct {
	prom, otel, unit, kind string
	labels                 []string
}

var lawBacktick = regexp.MustCompile("`([^`]*)`")

// lawSpec parses the metric table of doc/specs/observability-adapters.md.
func lawSpec(t testing.TB) []lawSpecRow {
	t.Helper()
	data, err := os.ReadFile("../../doc/specs/observability-adapters.md")
	if err != nil {
		t.Fatal(err)
	}
	var rows []lawSpecRow
	for _, line := range strings.Split(string(data), "\n") {
		if !strings.HasPrefix(line, "| `rumour_") {
			continue
		}
		cells := strings.Split(line, "|")
		if len(cells) < 6 {
			t.Fatalf("metric table row has %d cells: %s", len(cells), line)
		}
		row := lawSpecRow{kind: strings.TrimSpace(cells[3])}
		row.prom = lawBacktick.FindStringSubmatch(cells[1])[1]
		o := lawBacktick.FindAllStringSubmatch(cells[2], -1)
		row.otel = o[0][1]
		if len(o) > 1 {
			row.unit = o[1][1]
		}
		for _, l := range lawBacktick.FindAllStringSubmatch(cells[4], -1) {
			row.labels = append(row.labels, l[1])
		}
		slices.Sort(row.labels)
		rows = append(rows, row)
	}
	if len(rows) < 40 {
		t.Fatalf("parsed only %d metric rows from the spec; the table moved or the parser broke", len(rows))
	}
	return rows
}

// lawSeedKeys lists every series that must exist at zero right after New (and,
// with layers, right after ObserveRules).
func lawSeedKeys(spec []lawSpecRow, kinds, layers []string, histograms bool) map[string]bool {
	set := map[string]bool{}
	add := func(name string, kv ...string) { set[lawK(name, kv...)] = true }
	for _, row := range spec {
		if len(row.labels) == 0 && row.kind != "H" {
			add(row.prom)
		}
	}
	sources := []string{"other"}
	for _, k := range kinds {
		if !slices.Contains(sources, k) {
			sources = append(sources, k)
		}
	}
	for o := knowledge.Outcome(0); o.String() != "unknown"; o++ {
		add("rumour_spread_deliveries_total", "outcome", o.String())
		for _, s := range sources {
			add("rumour_fact_adds_total", "outcome", o.String(), "source", s)
		}
		if o != knowledge.Rejected {
			add("rumour_infer_derived_total", "outcome", o.String())
		}
	}
	for _, reason := range lawReasons(spread.Dropped{}.Each) {
		add("rumour_spread_dropped_total", "reason", reason)
	}
	for _, reason := range lawReasons(spread.Withheld{}.Each) {
		add("rumour_spread_withheld_total", "reason", reason)
	}
	for _, reason := range lawReasons(spread.SkippedListeners{}.Each) {
		add("rumour_spread_listeners_skipped_total", "reason", reason)
	}
	for _, reason := range spread.SkipReasons() {
		add("rumour_spread_skipped_total", "reason", reason)
	}
	for _, reason := range knowledge.AddErrorReasons() {
		add("rumour_fact_add_errors_total", "reason", reason)
	}
	for _, f := range []string{"wired", "none"} {
		add("rumour_fade_runs_total", "fader", f)
	}
	for _, m := range []rules.StopMode{rules.StopLayer, rules.StopAll} {
		add("rumour_rules_stopped_total", "mode", string(m))
	}
	for _, r := range []string{"ok", "duplicate", "invalid", "unknown_layer"} {
		add("rumour_rules_register_total", "result", r)
	}
	for _, r := range []string{"removed", "not_found"} {
		add("rumour_rules_unregister_total", "result", r)
	}
	for _, l := range layers {
		for _, m := range []string{"considered", "skipped", "fired", "action_errors"} {
			add("rumour_rules_"+m+"_total", "layer", l)
		}
		add("rumour_rules_registered", "layer", l)
	}
	if histograms {
		for _, h := range []string{"rumour_spread_delivered_hops", "rumour_spread_delivered_confidence"} {
			add(h + "_count")
			add(h + "_sum")
		}
		for _, op := range []string{"spread", "infer_run", "fade", "prune", "rules_process", "store_find"} {
			add("rumour_operation_duration_seconds_count", "op", op)
			add("rumour_operation_duration_seconds_sum", "op", op)
		}
	}
	return set
}

// lawBuckets returns a random bucket list and whether the spec says it is valid.
func lawBuckets(r *rand.Rand) ([]float64, bool) {
	n := r.Intn(5)
	var b []float64
	x := float64(r.Intn(3)) - 1
	for i := 0; i < n; i++ {
		x += 0.5 + float64(r.Intn(3))
		b = append(b, x)
	}
	if len(b) > 0 {
		switch r.Intn(8) {
		case 0:
			b[r.Intn(len(b))] = math.NaN()
		case 1:
			b[r.Intn(len(b))] = math.Inf(1 - 2*r.Intn(2))
		case 2:
			b = append(b, b[len(b)-1]) // duplicate
		case 3:
			slices.Reverse(b)
		case 4:
			b = append(b, math.Inf(1)) // a trailing +Inf is not accepted either
		}
	}
	valid := len(b) > 0
	for i, v := range b {
		if math.IsNaN(v) || math.IsInf(v, 0) || (i > 0 && v <= b[i-1]) {
			valid = false
		}
	}
	return b, valid
}

// lawSameSeries fails unless got has exactly the series in want, each at zero
// (or at the value nonzero gives for it).
func lawSameSeries(t *testing.T, when string, got lawSnapshot, want map[string]bool, nonzero map[string]float64) {
	t.Helper()
	var problems []string
	for k := range want {
		s, ok := got[k]
		switch {
		case !ok:
			problems = append(problems, "missing "+k)
		case s.v != nonzero[k]:
			problems = append(problems, fmt.Sprintf("%s = %v, want %v", k, s.v, nonzero[k]))
		}
	}
	for k := range got {
		if !want[k] {
			problems = append(problems, "unexpected "+k)
		}
	}
	if len(problems) > 0 {
		sort.Strings(problems)
		t.Fatalf("%s: %d series wrong: %s", when, len(problems), strings.Join(problems[:min(len(problems), 8)], "; "))
	}
}
