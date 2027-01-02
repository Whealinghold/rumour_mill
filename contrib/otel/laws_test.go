package rumourotel_test

// Law tests for the OpenTelemetry adapter. The scenario they share with the
// Prometheus adapter is in scenario_test.go.

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/Whealinghold/rumour_mill/internal/lawtest"
	"github.com/Whealinghold/rumour_mill/knowledge"
	"github.com/Whealinghold/rumour_mill/rules"
	"github.com/Whealinghold/rumour_mill/spread"

	rumourotel "github.com/Whealinghold/rumour_mill/contrib/otel"
)

// ---- adapter wiring for the scenario ---------------------------------------

// lawScrape reads every series of the reader's meter under its Prometheus
// name, translated through the documented name table.
func lawScrape(t testing.TB, names map[string]string, reader *sdkmetric.ManualReader) lawSnapshot {
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		panic(err)
	}
	out := lawSnapshot{}
	put := func(otel, suffix string, attrs []attribute.KeyValue, v float64) {
		base, ok := names[otel]
		if !ok {
			base = otel // undocumented: the laws report it as a mismatch
		}
		labels := map[string]string{}
		for _, a := range attrs {
			labels[string(a.Key)] = a.Value.AsString()
		}
		out[lawKey(base+suffix, labels)] = lawSeries{name: base, labels: labels, v: v}
	}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				for _, dp := range d.DataPoints {
					put(m.Name, "", dp.Attributes.ToSlice(), float64(dp.Value))
				}
			case metricdata.Gauge[int64]:
				for _, dp := range d.DataPoints {
					put(m.Name, "", dp.Attributes.ToSlice(), float64(dp.Value))
				}
			case metricdata.Histogram[float64]:
				for _, dp := range d.DataPoints {
					put(m.Name, "_count", dp.Attributes.ToSlice(), float64(dp.Count))
					put(m.Name, "_sum", dp.Attributes.ToSlice(), dp.Sum)
				}
			default:
				t.Errorf("metric %s has an unexpected data type %T", m.Name, m.Data)
			}
		}
	}
	return out
}

// lawOtelNames maps documented OTel names to Prometheus names.
func lawOtelNames(spec []lawSpecRow) map[string]string {
	out := map[string]string{}
	for _, row := range spec {
		out[row.otel] = row.prom
	}
	return out
}

// lawMk returns the wiring builder for a fresh meter provider per world; the
// last reader built is left in *readerOut when it is not nil.
func lawMk(t testing.TB, readerOut **sdkmetric.ManualReader) func([]string) *lawWiring {
	names := lawOtelNames(lawSpec(t))
	return func(kinds []string) *lawWiring {
		reader := sdkmetric.NewManualReader()
		if readerOut != nil {
			*readerOut = reader
		}
		m, err := rumourotel.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("laws"), rumourotel.WithSourceKinds(kinds...))
		if err != nil {
			t.Fatal(err)
		}
		return &lawWiring{spread: m.Spread(), infer: m.Infer(), store: m.Store(), kinds: kinds,
			observe: func(r *rules.Registry[int]) { m.ObserveRules(r) },
			scrape:  func() lawSnapshot { return lawScrape(t, names, reader) }}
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

// lawFlaky fails the call-th instrument creation and lets every other succeed.
type lawFlaky struct {
	noop.Meter
	calls  *int
	failAt int
	err    error
}

func (f lawFlaky) hit() error {
	*f.calls++
	if *f.calls == f.failAt {
		return f.err
	}
	return nil
}

func (f lawFlaky) Int64Counter(n string, o ...metric.Int64CounterOption) (metric.Int64Counter, error) {
	if err := f.hit(); err != nil {
		return nil, err
	}
	return f.Meter.Int64Counter(n, o...)
}

func (f lawFlaky) Int64Gauge(n string, o ...metric.Int64GaugeOption) (metric.Int64Gauge, error) {
	if err := f.hit(); err != nil {
		return nil, err
	}
	return f.Meter.Int64Gauge(n, o...)
}

func (f lawFlaky) Float64Histogram(n string, o ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	if err := f.hit(); err != nil {
		return nil, err
	}
	return f.Meter.Float64Histogram(n, o...)
}

// lawBounds drives one delivery through m's spreader, with a clock, and returns
// the explicit bucket bounds of every histogram that saw an observation.
func lawBounds(t *testing.T, m *rumourotel.Metrics, reader *sdkmetric.ManualReader) map[string][]float64 {
	t.Helper()
	tell, _ := knowledge.NewStore(knowledge.DefaultConfig())
	hear, _ := knowledge.NewStore(knowledge.DefaultConfig())
	tell.Add(knowledge.Fact{Type: "notice", Subject: "s", Source: "observed", Confidence: 1})
	c := &lawClock{r: rand.New(rand.NewSource(1)), base: time.Unix(0, 0)}
	sp, err := spread.New(spread.DefaultConfig(), m.Spread(), spread.WithClock(c.now))
	if err != nil {
		t.Fatal(err)
	}
	if res, err := sp.Spread(&lawPerson{"t", tell}, []spread.Holder{&lawPerson{"h", hear}}, 1); err != nil || len(res.Transfers) != 1 {
		t.Fatalf("drive: %+v %v", res, err)
	}
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	out := map[string][]float64{}
	for _, sm := range rm.ScopeMetrics {
		for _, mm := range sm.Metrics {
			if h, ok := mm.Data.(metricdata.Histogram[float64]); ok && len(h.DataPoints) > 0 {
				out[mm.Name] = h.DataPoints[0].Bounds
			}
		}
	}
	return out
}

func newLawMetrics(t testing.TB, opts ...rumourotel.Option) (*rumourotel.Metrics, *sdkmetric.ManualReader, error) {
	reader := sdkmetric.NewManualReader()
	m, err := rumourotel.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("laws"), opts...)
	return m, reader, err
}

func TestLaw_L53_NewRejectsBadInput(t *testing.T) {
	spec := lawSpec(t)
	names := lawOtelNames(spec)

	t.Run("every instrument creation failure is returned", func(t *testing.T) {
		injected := errors.New("injected")
		calls := 0
		if _, err := rumourotel.New(lawFlaky{calls: &calls, err: injected}); err != nil {
			t.Fatal(err)
		}
		if calls != len(spec) {
			t.Fatalf("New created %d instruments, the spec table documents %d", calls, len(spec))
		}
		for k := 1; k <= len(spec); k++ {
			n := 0
			m, err := rumourotel.New(lawFlaky{calls: &n, failAt: k, err: injected})
			if !errors.Is(err, injected) || m != nil {
				t.Errorf("instrument %d failed to create but New returned (%v, %v)", k, m, err)
			}
		}
	})

	t.Run("buckets", func(t *testing.T) {
		r := rand.New(rand.NewSource(53))
		options := map[string]func(...float64) rumourotel.Option{
			"duration": rumourotel.WithDurationBuckets, "hops": rumourotel.WithHopBuckets, "confidence": rumourotel.WithConfidenceBuckets}
		families := map[string]string{"duration": "rumour.operation.duration", "hops": "rumour.spread.delivered.hops", "confidence": "rumour.spread.delivered.confidence"}
		valid, invalid := 0, 0
		for i := 0; i < 400; i++ {
			name := lawPick(r, []string{"duration", "hops", "confidence"})
			b, ok := lawBuckets(r)
			m, reader, err := newLawMetrics(t, options[name](b...))
			if ok != (err == nil) {
				t.Fatalf("%s buckets %v: valid=%v but New returned %v", name, b, ok, err)
			}
			if !ok {
				invalid++
				continue
			}
			valid++
			if i%8 == 0 { // driving a delivery is the slow part, so sample
				if got := lawBounds(t, m, reader)[families[name]]; !slices.Equal(got, b) {
					t.Fatalf("%s buckets %v were not used: got %v", name, b, got)
				}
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
			_, reader, err := newLawMetrics(t, rumourotel.WithSourceKinds(kinds...))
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
			for _, s := range lawScrape(t, names, reader) {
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
		opts := []rumourotel.Option{rumourotel.WithSourceKinds(kinds...), rumourotel.WithHopBuckets(hops...)}
		kinds[0], kinds[1] = "", "zzz"
		hops[0], hops[1] = 9, 0
		m, reader, err := newLawMetrics(t, opts...)
		if err != nil {
			t.Fatalf("mutating the caller's slices after the option was built broke New: %v", err)
		}
		if got := lawBounds(t, m, reader)["rumour.spread.delivered.hops"]; !slices.Equal(got, []float64{1, 2, 3}) {
			t.Errorf("hop buckets = %v, want the originals", got)
		}
		if lawScrape(t, names, reader)[lawK("rumour_fact_adds_total", "outcome", "inserted", "source", "a")].name == "" {
			t.Error("source kind a was lost")
		}
	})
}

// ---- L56: every closed-set series exists at zero ----------------------------

func TestLaw_L56_SeriesAreSeededAtZero(t *testing.T) {
	spec := lawSpec(t)
	names := lawOtelNames(spec)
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
		m, reader, err := newLawMetrics(t, rumourotel.WithSourceKinds(kinds...))
		if err != nil {
			t.Fatal(err)
		}
		// OpenTelemetry histograms cannot be seeded without a fake observation: they are absent until used.
		lawSameSeries(t, fmt.Sprintf("after New (kinds %q)", kinds), lawScrape(t, names, reader), lawSeedKeys(spec, kinds, nil, false), nil)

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
		lawSameSeries(t, fmt.Sprintf("after ObserveRules (kinds %q, layers %q)", kinds, layers), lawScrape(t, names, reader), lawSeedKeys(spec, kinds, layers, false), counts)
	}
}

// ---- L57: both adapters expose the documented table --------------------------

func TestLaw_L57_ExposedMetricsMatchTheSpecTable(t *testing.T) {
	spec := lawSpec(t)
	var reader *sdkmetric.ManualReader
	w := newLawWorld(rand.New(rand.NewSource(57)), lawMk(t, &reader), nil)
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
	var rm metricdata.ResourceMetrics
	if err := reader.Collect(context.Background(), &rm); err != nil {
		t.Fatal(err)
	}
	exposed := map[string]metricdata.Metrics{}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			exposed[m.Name] = m
		}
	}
	keys := func(attrs ...[]attribute.KeyValue) [][]string {
		var out [][]string
		for _, a := range attrs {
			var ks []string
			for _, kv := range a {
				ks = append(ks, string(kv.Key))
			}
			slices.Sort(ks)
			out = append(out, ks)
		}
		return out
	}
	documented := map[string]bool{}
	for _, row := range spec {
		documented[row.otel] = true
		m, ok := exposed[row.otel]
		if !ok {
			t.Errorf("documented instrument %s (%s) is not exposed", row.otel, row.prom)
			continue
		}
		var kind string
		var sets [][]string
		switch d := m.Data.(type) {
		case metricdata.Sum[int64]:
			kind = "C"
			if !d.IsMonotonic {
				t.Errorf("%s is a counter but not monotonic", row.otel)
			}
			for _, dp := range d.DataPoints {
				sets = append(sets, keys(dp.Attributes.ToSlice())...)
			}
		case metricdata.Gauge[int64]:
			kind = "G"
			for _, dp := range d.DataPoints {
				sets = append(sets, keys(dp.Attributes.ToSlice())...)
			}
		case metricdata.Histogram[float64]:
			kind = "H"
			for _, dp := range d.DataPoints {
				sets = append(sets, keys(dp.Attributes.ToSlice())...)
			}
		}
		if kind != row.kind {
			t.Errorf("%s is a %q instrument, the spec says %q", row.otel, kind, row.kind)
		}
		if m.Unit != row.unit {
			t.Errorf("%s has unit %q, the spec says %q", row.otel, m.Unit, row.unit)
		}
		if m.Description == "" {
			t.Errorf("%s has no description", row.otel)
		}
		for _, s := range sets {
			if !slices.Equal(s, row.labels) && !(len(s) == 0 && len(row.labels) == 0) {
				t.Errorf("%s has a series with attributes %v, the spec says %v", row.otel, s, row.labels)
				break
			}
		}
	}
	for name := range exposed {
		if !documented[name] {
			t.Errorf("instrument %s is exposed but is not in the spec table", name)
		}
	}
}

// L58b: the rules hooks handle events the core may hand them at the edges. A
// negative duration is observed as 0; the rules_registered gauge is written
// for every event that reports a non-empty layer, and never for an unknown
// layer (caller-defined names must not create series).
func TestLaw_L58b_RulesHooksEdgeEvents(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	m, err := rumourotel.New(sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("laws"))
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

	got := lawScrape(t, lawOtelNames(lawSpec(t)), reader)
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
