package rumourprom_test

// Law tests for the Prometheus adapter. The scenario they share with the
// OpenTelemetry adapter is in scenario_test.go.

import (
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/Whealinghold/rumour_mill/internal/lawtest"
	"github.com/Whealinghold/rumour_mill/knowledge"
	"github.com/Whealinghold/rumour_mill/rules"
	"github.com/Whealinghold/rumour_mill/spread"

	rumourprom "github.com/Whealinghold/rumour_mill/contrib/prometheus"
)

// ---- adapter wiring for the scenario ---------------------------------------

// lawScrape reads every series of reg under its Prometheus name.
func lawScrape(reg *prometheus.Registry) lawSnapshot {
	fams, err := reg.Gather()
	if err != nil {
		panic(err)
	}
	out := lawSnapshot{}
	put := func(base, suffix string, labels map[string]string, v float64) {
		out[lawKey(base+suffix, labels)] = lawSeries{name: base, labels: labels, v: v}
	}
	for _, f := range fams {
		for _, m := range f.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			switch {
			case m.GetHistogram() != nil:
				put(f.GetName(), "_count", labels, float64(m.GetHistogram().GetSampleCount()))
				put(f.GetName(), "_sum", labels, m.GetHistogram().GetSampleSum())
			case f.GetType().String() == "GAUGE":
				put(f.GetName(), "", labels, m.GetGauge().GetValue())
			default:
				put(f.GetName(), "", labels, m.GetCounter().GetValue())
			}
		}
	}
	return out
}

// lawMk returns the wiring builder for a fresh registry per world; the last
// registry built is left in *regOut when it is not nil.
func lawMk(t testing.TB, regOut **prometheus.Registry) func([]string) *lawWiring {
	return func(kinds []string) *lawWiring {
		reg := prometheus.NewRegistry()
		if regOut != nil {
			*regOut = reg
		}
		m, err := rumourprom.New(reg, rumourprom.WithSourceKinds(kinds...))
		if err != nil {
			t.Fatal(err)
		}
		return &lawWiring{spread: m.Spread(), infer: m.Infer(), store: m.Store(), kinds: kinds,
			observe: func(r *rules.Registry[int]) { m.ObserveRules(r) },
			scrape:  func() lawSnapshot { return lawScrape(reg) }}
	}
}

// lawRequireCoverage fails when the generator never made a series non-zero
// that a law claims to have checked, so the law cannot pass vacuously.
func lawRequireCoverage(t *testing.T, cov map[string]bool) {
	t.Helper()
	if os.Getenv("LAW_SEED") != "" || os.Getenv("LAW_RANDOM") != "" {
		return // a replay runs one sequence only; a random base seed need not reach every path
	}
	has := func(prefix string) bool {
		for k := range cov {
			if strings.HasPrefix(k, prefix) {
				return true
			}
		}
		return false
	}
	need := func(name string, kv ...string) {
		t.Helper()
		if k := lawK(name, kv...); !cov[k] {
			t.Errorf("the generator never made %s non-zero", k)
		}
	}
	for _, r := range lawReasons(spread.Dropped{}.Each) {
		need("rumour_spread_dropped_total", "reason", r)
	}
	for _, r := range lawReasons(spread.Withheld{}.Each) {
		need("rumour_spread_withheld_total", "reason", r)
	}
	for _, r := range lawReasons(spread.SkippedListeners{}.Each) {
		need("rumour_spread_listeners_skipped_total", "reason", r)
	}
	for _, r := range spread.SkipReasons() {
		need("rumour_spread_skipped_total", "reason", r)
	}
	for _, r := range knowledge.AddErrorReasons() {
		need("rumour_fact_add_errors_total", "reason", r)
	}
	for _, o := range []string{"inserted", "replaced", "rejected"} {
		need("rumour_spread_deliveries_total", "outcome", o)
		if !has(lawK("rumour_fact_adds_total", "outcome", o)[:len("rumour_fact_adds_total{outcome=")+len(o)+2]) {
			t.Errorf("the generator never recorded an add with outcome %s", o)
		}
	}
	for _, o := range []string{"inserted", "replaced"} {
		need("rumour_infer_derived_total", "outcome", o)
	}
	for _, f := range []string{"wired", "none"} {
		need("rumour_fade_runs_total", "fader", f)
	}
	for _, m := range []string{"layer", "all"} {
		need("rumour_rules_stopped_total", "mode", m)
	}
	for _, r := range []string{"ok", "duplicate", "invalid", "unknown_layer"} {
		need("rumour_rules_register_total", "result", r)
	}
	for _, r := range []string{"removed", "not_found"} {
		need("rumour_rules_unregister_total", "result", r)
	}
	for _, op := range []string{"spread", "infer_run", "fade", "prune", "rules_process", "store_find"} {
		need("rumour_operation_duration_seconds_count", "op", op)
	}
	for _, n := range []string{"rumour_spread_calls_total", "rumour_spread_offered_total", "rumour_spread_errors_total",
		"rumour_holder_type_mismatch_total", "rumour_fact_evictions_total", "rumour_fact_pruned_total", "rumour_prune_runs_total",
		"rumour_fade_examined_total", "rumour_fade_changed_total", "rumour_fade_forgotten_total", "rumour_fade_invalid_total",
		"rumour_infer_runs_total", "rumour_infer_passes_total", "rumour_infer_truncated_total", "rumour_infer_errors_total",
		"rumour_rules_processed_total", "rumour_rules_unmatched_total", "rumour_rules_errors_total",
		"rumour_spread_delivered_hops_count", "rumour_spread_delivered_confidence_count"} {
		need(n)
	}
	for _, n := range []string{"rumour_rules_considered_total", "rumour_rules_skipped_total", "rumour_rules_fired_total", "rumour_rules_action_errors_total"} {
		if !has(n + "{") {
			t.Errorf("the generator never made %s non-zero", n)
		}
	}
	listed := false
	for k := range cov {
		if strings.HasPrefix(k, "rumour_fact_adds_total{") && !strings.Contains(k, `source="other"`) {
			listed = true
		}
	}
	if !listed {
		t.Error("the generator never recorded an add under a listed source kind")
	}
}

// ---- L55, L54, L58, H36: the laws every adapter shares ---------------------
// LAWS-COMMON-BEGIN

// L55: after any run of core operations with the adapter wired in, every
// counter and histogram equals a tally kept from the core's own results, no
// series carries a label outside its closed set, and nothing ever falls.
func TestLaw_L55_CountersEqualIndependentTally(t *testing.T) {
	cov := map[string]bool{}
	mk := lawMk(t, nil)
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name:       "counters equal an independent tally",
		Setup:      func(r *rand.Rand) *lawWorld { return newLawWorld(r, mk, cov) },
		Actions:    lawActions(),
		Invariants: []func(*lawWorld) error{(*lawWorld).invariant},
	}, lawtest.WithRuns(80), lawtest.WithMaxLen(40), lawtest.WithMinSteps(1000))
	lawRequireCoverage(t, cov)
}

// L54: the source label is bounded. Whatever source strings facts carry, the
// fact_adds series set is exactly outcomes x (listed kinds + "other").
func TestLaw_L54_SourceLabelIsBounded(t *testing.T) {
	cov := map[string]bool{}
	mk := lawMk(t, nil)
	addOdd := lawtest.Action[*lawWorld]{Name: "add-odd-source", Weight: 14, Run: func(w *lawWorld, r *rand.Rand) (string, error) {
		odd := []string{"", "other", "Other", "observed", "heard", " ", "a\nb", `"q"`, strings.Repeat("x", 300), "Ünï", "{}",
			fmt.Sprintf("source-%d", r.Intn(1_000_000)), string([]byte{byte(r.Intn(256)), byte(r.Intn(256))})}
		f := knowledge.Fact{ID: fmt.Sprintf("odd-%d", r.Intn(1<<30)), Type: "notice", Subject: "s", Confidence: 0.9, Source: lawPick(r, odd)}
		w.now++
		_, err := w.stores[r.Intn(len(w.stores))].Add(f)
		_ = err // an empty source is an add error, not a series
		return fmt.Sprintf("Add(source %q)", f.Source), nil
	}}
	seriesBounded := func(w *lawWorld) error {
		sources := map[string]bool{"other": true}
		for _, k := range w.wire.kinds {
			sources[k] = true
		}
		n := 0
		for _, s := range w.wire.scrape() {
			if s.name != "rumour_fact_adds_total" {
				continue
			}
			n++
			if !sources[s.labels["source"]] {
				return fmt.Errorf("source label %q is not a listed kind or other", s.labels["source"])
			}
		}
		if want := 3 * len(sources); n != want {
			return fmt.Errorf("%d fact_adds series, want %d (3 outcomes x %d sources)", n, want, len(sources))
		}
		return nil
	}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name:       "source label bounded",
		Setup:      func(r *rand.Rand) *lawWorld { return newLawWorld(r, mk, cov) },
		Actions:    append(lawActions(), addOdd),
		Invariants: []func(*lawWorld) error{(*lawWorld).invariant, seriesBounded},
	}, lawtest.WithRuns(40), lawtest.WithMaxLen(40), lawtest.WithMinSteps(600))
}

// L58: rumour_store_size is the size of the store last touched, and
// rumour_store_size_max is a high-water mark: it never falls and is never below
// the size of any store or of the size gauge.
func TestLaw_L58_StoreSizeAndHighWaterMark(t *testing.T) {
	mk := lawMk(t, nil)
	prevMax := map[*lawWorld]float64{}
	sizes := func(w *lawWorld) error {
		got := w.wire.scrape()
		size, smax := got["rumour_store_size"].v, got["rumour_store_size_max"].v
		if want := float64(w.stores[w.touched].Len()); size != want {
			return fmt.Errorf("rumour_store_size = %v but the store last touched (%d) holds %v", size, w.touched, want)
		}
		if smax < size {
			return fmt.Errorf("size_max %v is below size %v", smax, size)
		}
		for i, s := range w.stores {
			if float64(s.Len()) > smax {
				return fmt.Errorf("store %d holds %d facts, above size_max %v", i, s.Len(), smax)
			}
		}
		if smax < prevMax[w] {
			return fmt.Errorf("size_max fell from %v to %v", prevMax[w], smax)
		}
		prevMax[w] = smax
		return nil
	}
	lawtest.Run(t, lawtest.Law[*lawWorld]{
		Name:       "store size gauges",
		Setup:      func(r *rand.Rand) *lawWorld { return newLawWorld(r, mk, nil) },
		Actions:    lawActions(),
		Invariants: []func(*lawWorld) error{sizes},
	}, lawtest.WithRuns(50), lawtest.WithMaxLen(40), lawtest.WithMinSteps(600))
}

// H36: wiring the adapter (and the clocks it times with) never changes what
// the core returns or what the stores and the registry end up holding.
func TestLaw_H36_WiringNeverChangesOutcomes(t *testing.T) {
	type twin struct{ wired, plain *lawWorld }
	mk := lawMk(t, nil)
	var actions []lawtest.Action[*twin]
	for _, op := range lawOps() {
		actions = append(actions, lawtest.Action[*twin]{Name: op.name, Weight: op.weight, Run: func(tw *twin, r *rand.Rand) (string, error) {
			seed := r.Int63()
			desc, a := op.fn(tw.wired, rand.New(rand.NewSource(seed)))
			_, b := op.fn(tw.plain, rand.New(rand.NewSource(seed)))
			if a != b {
				return desc, fmt.Errorf("the core returned different results:\n  wired: %s\n  plain: %s", a, b)
			}
			return desc, nil
		}})
	}
	lawtest.Run(t, lawtest.Law[*twin]{
		Name: "wiring never changes outcomes",
		Setup: func(r *rand.Rand) *twin {
			seed := r.Int63()
			return &twin{newLawWorld(rand.New(rand.NewSource(seed)), mk, nil), newLawWorld(rand.New(rand.NewSource(seed)), nil, nil)}
		},
		Actions: actions,
		Invariants: []func(*twin) error{
			func(tw *twin) error {
				if a, b := tw.wired.dump(), tw.plain.dump(); a != b {
					return fmt.Errorf("state diverged:\n  wired: %s\n  plain: %s", a, b)
				}
				return nil
			},
			func(tw *twin) error { return tw.wired.invariant() },
		},
	}, lawtest.WithRuns(40), lawtest.WithMaxLen(40), lawtest.WithMinSteps(600))
}

// L56 (drift guard): Each must report every reason field of the core's result
// types exactly once, so a reason added to the core is either reported (and
// then seeded and counted by the adapters) or this law fails.
func TestLaw_L56_EachReportsEveryReasonField(t *testing.T) {
	for name, tc := range map[string]struct {
		value any
		each  func(any) func(func(string, int))
	}{
		"Dropped":          {spread.Dropped{}, func(v any) func(func(string, int)) { return v.(spread.Dropped).Each }},
		"Withheld":         {spread.Withheld{}, func(v any) func(func(string, int)) { return v.(spread.Withheld).Each }},
		"SkippedListeners": {spread.SkippedListeners{}, func(v any) func(func(string, int)) { return v.(spread.SkippedListeners).Each }},
	} {
		t.Run(name, func(t *testing.T) {
			v := reflect.New(reflect.TypeOf(tc.value)).Elem()
			for i := 0; i < v.NumField(); i++ {
				if v.Field(i).Kind() != reflect.Int {
					t.Fatalf("field %s is not an int counter", v.Type().Field(i).Name)
				}
				v.Field(i).SetInt(int64(i + 1))
			}
			seen := map[string]int{}
			var order []int
			tc.each(v.Interface())(func(reason string, n int) {
				seen[reason]++
				order = append(order, n)
			})
			if len(seen) != v.NumField() {
				t.Errorf("Each reported %d distinct reasons for %d fields: %v", len(seen), v.NumField(), seen)
			}
			for reason, n := range seen {
				if n != 1 {
					t.Errorf("reason %q reported %d times", reason, n)
				}
				if !regexp.MustCompile(`^[a-z]+(_[a-z]+)*$`).MatchString(reason) {
					t.Errorf("reason %q is not snake_case", reason)
				}
			}
			slices.Sort(order)
			for i, n := range order {
				if n != i+1 {
					t.Errorf("the counts Each reported are %v, want every field once (1..%d)", order, v.NumField())
					break
				}
			}
		})
	}
	for name, rs := range map[string][]string{"SkipReasons": spread.SkipReasons(), "AddErrorReasons": knowledge.AddErrorReasons()} {
		if len(rs) == 0 || len(slices.Compact(slices.Sorted(slices.Values(rs)))) != len(rs) {
			t.Errorf("%s = %v: want a non-empty list without duplicates", name, rs)
		}
	}
	// Outcomes are enumerated until the first unknown value; a new Outcome must be seeded.
	n := 0
	for o := knowledge.Outcome(0); o.String() != "unknown"; o++ {
		n++
	}
	if n != 3 {
		t.Errorf("knowledge.Outcome has %d named values; the adapters seed rejected, inserted and replaced, so extend them and this law", n)
	}
}

// L57 (mapping rule): the documented OTel name is the Prometheus name with
// "_" as ".", without "_total" and a "_seconds" unit suffix, except that
// holder_type_mismatch keeps its underscore; counters end in _total.
func TestLaw_L57_SpecTableFollowsTheNamingRule(t *testing.T) {
	seen := map[string]bool{}
	for _, row := range lawSpec(t) {
		if seen[row.prom] || seen[row.otel] {
			t.Errorf("%s / %s appears twice in the spec table", row.prom, row.otel)
		}
		seen[row.prom], seen[row.otel] = true, true
		base := strings.TrimSuffix(row.prom, "_total")
		if row.unit == "s" {
			base = strings.TrimSuffix(base, "_seconds")
		}
		want := strings.ReplaceAll(base, "_", ".")
		want = strings.ReplaceAll(want, "type.mismatch", "type_mismatch")
		if row.otel != want {
			t.Errorf("%s: spec says OTel name %s, the rule gives %s", row.prom, row.otel, want)
		}
		if isTotal := strings.HasSuffix(row.prom, "_total"); isTotal != (row.kind == "C") {
			t.Errorf("%s: kind %s but _total suffix is %v", row.prom, row.kind, isTotal)
		}
	}
}

// LAWS-COMMON-END

// ---- L53: New validates its options ----------------------------------------

func TestLaw_L53_NewRejectsBadInput(t *testing.T) {
	t.Run("duplicate registerer", func(t *testing.T) {
		reg := prometheus.NewRegistry()
		if _, err := rumourprom.New(reg); err != nil {
			t.Fatal(err)
		}
		before, _ := reg.Gather()
		if _, err := rumourprom.New(reg); err == nil {
			t.Fatal("a second New on the same registerer returned no error")
		}
		after, _ := reg.Gather()
		if len(before) != len(after) {
			t.Errorf("the failed New changed the registry: %d families before, %d after", len(before), len(after))
		}
	})

	t.Run("buckets", func(t *testing.T) {
		r := rand.New(rand.NewSource(53))
		options := map[string]func(...float64) rumourprom.Option{
			"duration": rumourprom.WithDurationBuckets, "hops": rumourprom.WithHopBuckets, "confidence": rumourprom.WithConfidenceBuckets}
		families := map[string]string{"duration": "rumour_operation_duration_seconds", "hops": "rumour_spread_delivered_hops", "confidence": "rumour_spread_delivered_confidence"}
		valid, invalid := 0, 0
		for i := 0; i < 400; i++ {
			name := lawPick(r, []string{"duration", "hops", "confidence"})
			b, ok := lawBuckets(r)
			reg := prometheus.NewRegistry()
			_, err := rumourprom.New(reg, options[name](b...))
			if ok != (err == nil) {
				t.Fatalf("%s buckets %v: valid=%v but New returned %v", name, b, ok, err)
			}
			if !ok {
				invalid++
				if fams, _ := reg.Gather(); len(fams) != 0 {
					t.Fatalf("%s buckets %v: New failed but left %d families registered", name, b, len(fams))
				}
				continue
			}
			valid++
			if got := bounds(t, reg, families[name]); name != "duration" && !slices.Equal(got, b) || name == "duration" && !slices.Equal(got[:len(b)], b) {
				t.Fatalf("%s buckets %v were not used: got %v", name, b, got)
			}
		}
		if valid < 50 || invalid < 50 {
			t.Errorf("the generator is lopsided: %d valid, %d invalid", valid, invalid)
		}
	})

	t.Run("source kinds", func(t *testing.T) {
		r := rand.New(rand.NewSource(530))
		pool := []string{"a", "b", "other", "", "a", "Z", "other"}
		errs, oks := 0, 0
		for i := 0; i < 300; i++ {
			var kinds []string
			for n := r.Intn(6); n > 0; n-- {
				kinds = append(kinds, lawPick(r, pool))
			}
			reg := prometheus.NewRegistry()
			_, err := rumourprom.New(reg, rumourprom.WithSourceKinds(kinds...))
			if slices.Contains(kinds, "") != (err != nil) {
				t.Fatalf("kinds %q: New returned %v", kinds, err)
			}
			if err != nil {
				errs++
				continue
			}
			oks++
			sources := map[string]bool{"other": true}
			for _, k := range kinds {
				sources[k] = true
			}
			n := 0
			for _, s := range lawScrape(reg) {
				if s.name == "rumour_fact_adds_total" {
					n++
					if !sources[s.labels["source"]] {
						t.Fatalf("kinds %q: unexpected source %q", kinds, s.labels["source"])
					}
				}
			}
			if n != 3*len(sources) {
				t.Fatalf("kinds %q: %d fact_adds series, want %d (duplicates and \"other\" collapse)", kinds, n, 3*len(sources))
			}
		}
		if errs < 30 || oks < 30 {
			t.Errorf("the generator is lopsided: %d errors, %d successes", errs, oks)
		}
	})

	t.Run("options copy their argument", func(t *testing.T) {
		kinds, hops := []string{"a", "b"}, []float64{1, 2, 3}
		opts := []rumourprom.Option{rumourprom.WithSourceKinds(kinds...), rumourprom.WithHopBuckets(hops...)}
		kinds[0], kinds[1] = "", "zzz"
		hops[0], hops[1] = 9, 0
		reg := prometheus.NewRegistry()
		if _, err := rumourprom.New(reg, opts...); err != nil {
			t.Fatalf("mutating the caller's slices after the option was built broke New: %v", err)
		}
		if got := bounds(t, reg, "rumour_spread_delivered_hops"); !slices.Equal(got, []float64{1, 2, 3}) {
			t.Errorf("hop buckets = %v, want the originals", got)
		}
		if lawScrape(reg)[lawK("rumour_fact_adds_total", "outcome", "inserted", "source", "a")].name == "" {
			t.Error("source kind a was lost")
		}
	})

	t.Run("a failed New leaves the registerer as found", func(t *testing.T) {
		scratch := prometheus.NewRegistry()
		sm, err := rumourprom.New(scratch)
		if err != nil {
			t.Fatal(err)
		}
		layered, _ := rules.NewRegistry(rules.DefaultConfig(), rules.Layer[int]{Name: "x"})
		sm.ObserveRules(layered) // the per-layer families exist only once a layer is seeded
		fams, _ := scratch.Gather()
		help := map[string]string{}
		for _, f := range fams {
			help[f.GetName()] = f.GetHelp()
		}
		for _, row := range lawSpec(t) {
			reg := prometheus.NewRegistry()
			// A collector with the adapter's own descriptor, so New collides at exactly this metric.
			pre := lawDescOnly{prometheus.NewDesc(row.prom, help[row.prom], row.labels, nil)}
			reg.MustRegister(pre)
			if _, err := rumourprom.New(reg); err == nil {
				t.Errorf("New succeeded although %s was already registered", row.prom)
				continue
			}
			if !reg.Unregister(pre) {
				t.Errorf("colliding on %s: the pre-registered collector vanished", row.prom)
				continue
			}
			// Anything the failed New left behind would make this second New collide.
			if _, err := rumourprom.New(reg); err != nil {
				t.Errorf("after a failed New colliding on %s the registry could not be reused: %v", row.prom, err)
			}
		}
	})
}

// lawDescOnly is a collector that only describes one metric.
type lawDescOnly struct{ d *prometheus.Desc }

func (c lawDescOnly) Describe(ch chan<- *prometheus.Desc) { ch <- c.d }
func (c lawDescOnly) Collect(chan<- prometheus.Metric)    {}

// ---- L56: every closed-set series exists at zero ----------------------------

func TestLaw_L56_SeriesAreSeededAtZero(t *testing.T) {
	spec := lawSpec(t)
	r := rand.New(rand.NewSource(56))
	for i := 0; i < 80; i++ {
		var kinds, layers []string
		for _, k := range []string{"observed", "relayed", "other", "heard", "observed"} {
			if lawtest.Chance(r, 0.4) {
				kinds = append(kinds, k)
			}
		}
		for _, l := range []string{"world", "group", "self", "extra"} {
			if lawtest.Chance(r, 0.5) {
				layers = append(layers, l)
			}
		}
		reg := prometheus.NewRegistry()
		m, err := rumourprom.New(reg, rumourprom.WithSourceKinds(kinds...))
		if err != nil {
			t.Fatal(err)
		}
		lawSameSeries(t, fmt.Sprintf("after New (kinds %q)", kinds), lawScrape(reg), lawSeedKeys(spec, kinds, nil, true), nil)

		var rl []rules.Layer[int]
		for _, l := range layers {
			rl = append(rl, rules.Layer[int]{Name: l})
		}
		rr, err := rules.NewRegistry(rules.DefaultConfig(), rl...)
		if err != nil {
			t.Fatal(err)
		}
		counts := map[string]float64{}
		for _, l := range layers {
			for n := r.Intn(3); n > 0; n-- {
				if err := rr.Register(l, "", rules.Rule[int]{ID: fmt.Sprintf("r%d", n), Event: "ping"}); err != nil {
					t.Fatal(err)
				}
			}
			counts[lawK("rumour_rules_registered", "layer", l)] = float64(rr.RuleCount(l))
		}
		m.ObserveRules(rr)
		lawSameSeries(t, fmt.Sprintf("after ObserveRules (kinds %q, layers %q)", kinds, layers), lawScrape(reg), lawSeedKeys(spec, kinds, layers, true), counts)
	}
}

// ---- L57: both adapters expose the documented table --------------------------

func TestLaw_L57_ExposedMetricsMatchTheSpecTable(t *testing.T) {
	spec := lawSpec(t)
	var reg *prometheus.Registry
	w := newLawWorld(rand.New(rand.NewSource(57)), lawMk(t, &reg), nil)
	r := rand.New(rand.NewSource(570))
	ops := lawOps()
	total := 0
	for _, op := range ops {
		total += op.weight
	}
	for i := 0; i < 800; i++ {
		n := r.Intn(total)
		for _, op := range ops {
			if n < op.weight {
				op.fn(w, r)
				break
			}
			n -= op.weight
		}
	}
	fams, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]int{}
	for i, f := range fams {
		byName[f.GetName()] = i
	}
	kindOf := map[string]string{"COUNTER": "C", "GAUGE": "G", "HISTOGRAM": "H"}
	documented := map[string]bool{}
	for _, row := range spec {
		documented[row.prom] = true
		i, ok := byName[row.prom]
		if !ok {
			t.Errorf("documented metric %s is not exposed", row.prom)
			continue
		}
		f := fams[i]
		if got := kindOf[f.GetType().String()]; got != row.kind {
			t.Errorf("%s is a %s, the spec says %s", row.prom, got, row.kind)
		}
		if f.GetHelp() == "" {
			t.Errorf("%s has no help text", row.prom)
		}
		for _, m := range f.GetMetric() {
			var labels []string
			for _, l := range m.GetLabel() {
				labels = append(labels, l.GetName())
			}
			slices.Sort(labels)
			if !slices.Equal(labels, row.labels) && !(len(labels) == 0 && len(row.labels) == 0) {
				t.Errorf("%s has a series with labels %v, the spec says %v", row.prom, labels, row.labels)
				break
			}
		}
	}
	for _, f := range fams {
		if !documented[f.GetName()] {
			t.Errorf("metric %s is exposed but is not in the spec table", f.GetName())
		}
	}
}

// L58b: the rules hooks handle events the core may hand them at the edges. A
// negative duration is observed as 0; the rules_registered gauge is written
// for every event that reports a non-empty layer, and never for an unknown
// layer (caller-defined names must not create series).
func TestLaw_L58b_RulesHooksEdgeEvents(t *testing.T) {
	reg := prometheus.NewRegistry()
	m, err := rumourprom.New(reg)
	if err != nil {
		t.Fatal(err)
	}
	h := m.Rules()
	h.OnProcessDone(-time.Second)
	h.OnProcessDone(3 * time.Millisecond)
	h.OnRegister(rules.RegisterEvent{Layer: "ghost", Err: rules.ErrUnknownLayer})
	h.OnRegister(rules.RegisterEvent{Layer: "ghost2", Err: rules.ErrInvalidRule})
	h.OnRegister(rules.RegisterEvent{Layer: "dup", Err: rules.ErrDuplicateRule, Count: 2})
	h.OnRegister(rules.RegisterEvent{Layer: "ok", Count: 1})
	h.OnUnregister(rules.UnregisterEvent{Layer: "ghost3"})
	h.OnUnregister(rules.UnregisterEvent{Layer: "miss", Count: 3})
	h.OnUnregister(rules.UnregisterEvent{Layer: "gone", Removed: true})

	got := lawScrape(reg)
	val := func(name string, kv ...string) (float64, bool) { s, ok := got[lawK(name, kv...)]; return s.v, ok }
	if v, _ := val("rumour_operation_duration_seconds_sum", "op", "rules_process"); v != 0.003 {
		t.Errorf("duration sum = %v, want 0.003 (negative observed as 0)", v)
	}
	if v, _ := val("rumour_operation_duration_seconds_count", "op", "rules_process"); v != 2 {
		t.Errorf("duration count = %v, want 2", v)
	}
	for layer, want := range map[string]float64{"dup": 2, "ok": 1, "miss": 3, "gone": 0} {
		if v, ok := val("rumour_rules_registered", "layer", layer); !ok || v != want {
			t.Errorf("rules_registered{%s} = %v (present %v), want %v", layer, v, ok, want)
		}
	}
	for _, layer := range []string{"ghost", "ghost2", "ghost3"} {
		if _, ok := val("rumour_rules_registered", "layer", layer); ok {
			t.Errorf("rules_registered{%s} exists for a layer that is not registered", layer)
		}
	}
}
