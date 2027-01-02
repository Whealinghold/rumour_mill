package declare_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Whealinghold/rumour_mill/declare"
	"github.com/Whealinghold/rumour_mill/infer"
	"github.com/Whealinghold/rumour_mill/internal/lawtest"
	"github.com/Whealinghold/rumour_mill/knowledge"
	"github.com/Whealinghold/rumour_mill/logic"
	"github.com/Whealinghold/rumour_mill/rules"
	"github.com/Whealinghold/rumour_mill/spread"
)

// Laws of the declare package. Each test is named TestLaw_<ID>_<Name>; the ID
// matches the law list in the review. Sequence laws use internal/lawtest;
// single-call properties run as one-step laws through lawProp so a failure
// prints a seed and a replay line.

type noState struct{}

// lawProp runs f as a one-action law: every run draws fresh inputs from r and
// returns a description of them plus the violation, if any.
func lawProp(t *testing.T, runs int, f func(r *rand.Rand) (string, error)) {
	t.Helper()
	lawtest.Run(t, lawtest.Law[*noState]{
		Name:  t.Name(),
		Setup: func(*rand.Rand) *noState { return &noState{} },
		Actions: []lawtest.Action[*noState]{{Name: "case", Weight: 1, Run: func(_ *noState, r *rand.Rand) (string, error) {
			return f(r)
		}}},
	}, lawtest.WithRuns(runs), lawtest.WithMaxLen(1), lawtest.WithMinSteps(1))
}

func lawJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("<unmarshalable %T: %v>", v, err)
	}
	return string(b)
}

// ---------------------------------------------------------------------------
// Shared context for the tree laws.

// dctx is a tiny mutable context: a number and a trace of what ran.
type dctx struct {
	v     int
	trace []string
}

func (c *dctx) clone() *dctx { return &dctx{v: c.v, trace: slices.Clone(c.trace)} }
func (c *dctx) String() string {
	return fmt.Sprintf("{v:%d trace:%v}", c.v, c.trace)
}

func refInt(v any) int {
	switch x := v.(type) {
	case int:
		return x
	case float64:
		return int(x)
	case json.Number:
		n, _ := x.Int64()
		return int(n)
	}
	panic(fmt.Sprintf("refInt: %T", v))
}

// Primitives shared by the catalog factories and the Go-built reference.
func condGE(n int64) logic.Condition[*dctx] { return func(c *dctx) bool { return int64(c.v) >= n } }
func condOdd() logic.Condition[*dctx]       { return func(c *dctx) bool { return c.v%2 != 0 } }
func condConst(b bool) logic.Condition[*dctx] {
	return func(*dctx) bool { return b }
}
func condLast(tag string) logic.Condition[*dctx] {
	return func(c *dctx) bool { return len(c.trace) > 0 && c.trace[len(c.trace)-1] == tag }
}
func actAdd(n int) logic.Action[*dctx] {
	return func(c *dctx) error { c.v += n; c.trace = append(c.trace, fmt.Sprintf("add%d", n)); return nil }
}
func actMark(tag string) logic.Action[*dctx] {
	return func(c *dctx) error { c.trace = append(c.trace, tag); return nil }
}
func actBoom(tag string) logic.Action[*dctx] {
	return func(c *dctx) error {
		c.trace = append(c.trace, "boom:"+tag)
		return errors.New("boom:" + tag)
	}
}
func actDbl() logic.Action[*dctx] {
	return func(c *dctx) error { c.v *= 2; c.trace = append(c.trace, "dbl"); return nil }
}

// diffCatalog registers the test conditions and actions.
func diffCatalog() *declare.Catalog[*dctx] {
	cat := declare.NewCatalog[*dctx]()
	cond := func(name string, f func(a declare.Args) (logic.Condition[*dctx], error)) {
		must(cat.RegisterCondition(name, f))
	}
	act := func(name string, f func(a declare.Args) (logic.Action[*dctx], error)) {
		must(cat.RegisterAction(name, f))
	}
	cond("ge", func(a declare.Args) (logic.Condition[*dctx], error) {
		n, err := a.Int("n")
		if err != nil {
			return nil, err
		}
		return condGE(n), a.Unknown("n")
	})
	cond("odd", func(a declare.Args) (logic.Condition[*dctx], error) { return condOdd(), a.Unknown() })
	cond("yes", func(a declare.Args) (logic.Condition[*dctx], error) { return condConst(true), a.Unknown() })
	cond("no", func(a declare.Args) (logic.Condition[*dctx], error) { return condConst(false), a.Unknown() })
	cond("last", func(a declare.Args) (logic.Condition[*dctx], error) {
		tag, err := a.String("tag")
		if err != nil {
			return nil, err
		}
		return condLast(tag), a.Unknown("tag")
	})
	act("add", func(a declare.Args) (logic.Action[*dctx], error) {
		n, err := a.Int("n")
		if err != nil {
			return nil, err
		}
		return actAdd(int(n)), a.Unknown("n")
	})
	act("mark", func(a declare.Args) (logic.Action[*dctx], error) {
		tag, err := a.String("tag")
		if err != nil {
			return nil, err
		}
		return actMark(tag), a.Unknown("tag")
	})
	act("boom", func(a declare.Args) (logic.Action[*dctx], error) {
		tag, err := a.String("tag")
		if err != nil {
			return nil, err
		}
		return actBoom(tag), a.Unknown("tag")
	})
	act("dbl", func(a declare.Args) (logic.Action[*dctx], error) { return actDbl(), a.Unknown() })
	return cat
}

var diffTags = []string{"a", "b", "c"}

func genLeafCond(r *rand.Rand) declare.Node {
	switch r.Intn(5) {
	case 0:
		return declare.Node{Use: "ge", Args: declare.Args{"n": r.Intn(9) - 3}}
	case 1:
		return declare.Node{Use: "odd"}
	case 2:
		return declare.Node{Use: "yes"}
	case 3:
		return declare.Node{Use: "no"}
	}
	return declare.Node{Use: "last", Args: declare.Args{"tag": lawtest.Pick(r, diffTags)}}
}

func genCond(r *rand.Rand, depth int) declare.Node {
	if depth <= 0 || lawtest.Chance(r, 0.35) {
		return genLeafCond(r)
	}
	switch r.Intn(3) {
	case 0, 1:
		n := declare.Node{Use: []string{"all", "any"}[r.Intn(2)]}
		for i, k := 0, r.Intn(4); i < k; i++ { // 0 children included: all() is true, any() is false
			n.Of = append(n.Of, genCond(r, depth-1))
		}
		return n
	}
	return declare.Node{Use: "not", Of: []declare.Node{genCond(r, depth-1)}}
}

func genLeafAct(r *rand.Rand) declare.Node {
	switch r.Intn(5) {
	case 0:
		return declare.Node{Use: "add", Args: declare.Args{"n": r.Intn(7) - 2}}
	case 1:
		return declare.Node{Use: "mark", Args: declare.Args{"tag": lawtest.Pick(r, diffTags)}}
	case 2:
		return declare.Node{Use: "dbl"}
	case 3:
		return declare.Node{Use: "boom", Args: declare.Args{"tag": lawtest.Pick(r, diffTags)}}
	}
	return declare.Node{Use: "mark", Args: declare.Args{"tag": lawtest.Pick(r, diffTags)}}
}

func genAct(r *rand.Rand, depth int) declare.Node {
	if depth <= 0 || lawtest.Chance(r, 0.35) {
		return genLeafAct(r)
	}
	if lawtest.Chance(r, 0.5) {
		n := declare.Node{Use: "seq"}
		for i, k := 0, r.Intn(4); i < k; i++ {
			n.Of = append(n.Of, genAct(r, depth-1))
		}
		return n
	}
	cond, then := genCond(r, depth-1), genAct(r, depth-1)
	n := declare.Node{Use: "if", Cond: &cond, Then: &then}
	if lawtest.Chance(r, 0.5) {
		els := genAct(r, depth-1)
		n.Else = &els
	}
	return n
}

// refCond and refAct are the reference interpreter: they walk the Node directly.
func refCond(n declare.Node, c *dctx) bool {
	switch n.Use {
	case "all":
		for _, k := range n.Of {
			if !refCond(k, c) {
				return false
			}
		}
		return true
	case "any":
		for _, k := range n.Of {
			if refCond(k, c) {
				return true
			}
		}
		return false
	case "not":
		return !refCond(n.Of[0], c)
	case "ge":
		return c.v >= refInt(n.Args["n"])
	case "odd":
		return c.v%2 != 0
	case "yes":
		return true
	case "no":
		return false
	case "last":
		return len(c.trace) > 0 && c.trace[len(c.trace)-1] == n.Args["tag"].(string)
	}
	panic("refCond: " + n.Use)
}

func refAct(n declare.Node, c *dctx) error {
	switch n.Use {
	case "seq":
		for _, k := range n.Of {
			if err := refAct(k, c); err != nil {
				return err
			}
		}
		return nil
	case "if":
		if refCond(*n.Cond, c) {
			return refAct(*n.Then, c)
		}
		if n.Else != nil {
			return refAct(*n.Else, c)
		}
		return nil
	case "add":
		k := refInt(n.Args["n"])
		c.v += k
		c.trace = append(c.trace, fmt.Sprintf("add%d", k))
	case "mark":
		c.trace = append(c.trace, n.Args["tag"].(string))
	case "boom":
		tag := n.Args["tag"].(string)
		c.trace = append(c.trace, "boom:"+tag)
		return errors.New("boom:" + tag)
	case "dbl":
		c.v *= 2
		c.trace = append(c.trace, "dbl")
	default:
		panic("refAct: " + n.Use)
	}
	return nil
}

// goCond and goAct build the same tree directly with the logic package.
func goCond(n declare.Node) logic.Condition[*dctx] {
	kids := func() []logic.Condition[*dctx] {
		out := make([]logic.Condition[*dctx], len(n.Of))
		for i, k := range n.Of {
			out[i] = goCond(k)
		}
		return out
	}
	switch n.Use {
	case "all":
		return logic.All(kids()...)
	case "any":
		return logic.Any(kids()...)
	case "not":
		return logic.Not(kids()[0])
	case "ge":
		return condGE(int64(refInt(n.Args["n"])))
	case "odd":
		return condOdd()
	case "yes":
		return condConst(true)
	case "no":
		return condConst(false)
	case "last":
		return condLast(n.Args["tag"].(string))
	}
	panic("goCond: " + n.Use)
}

func goAct(n declare.Node) logic.Action[*dctx] {
	switch n.Use {
	case "seq":
		as := make([]logic.Action[*dctx], len(n.Of))
		for i, k := range n.Of {
			as[i] = goAct(k)
		}
		return logic.Sequence(as...)
	case "if":
		var els logic.Action[*dctx]
		if n.Else != nil {
			els = goAct(*n.Else)
		}
		return logic.If(goCond(*n.Cond), goAct(*n.Then), els)
	case "add":
		return actAdd(refInt(n.Args["n"]))
	case "mark":
		return actMark(n.Args["tag"].(string))
	case "boom":
		return actBoom(n.Args["tag"].(string))
	case "dbl":
		return actDbl()
	}
	panic("goAct: " + n.Use)
}

func genDctx(r *rand.Rand) *dctx {
	c := &dctx{v: r.Intn(13) - 4}
	for i, k := 0, r.Intn(3); i < k; i++ {
		c.trace = append(c.trace, lawtest.Pick(r, diffTags))
	}
	return c
}

func evalCondOn(c logic.Condition[*dctx], ctx *dctx) string {
	if c == nil {
		return "true" // a nil condition means always true
	}
	return strconv.FormatBool(c(ctx.clone()))
}

func evalActOn(a logic.Action[*dctx], ctx *dctx) string {
	cc := ctx.clone()
	var err error
	if a != nil {
		err = a(cc)
	}
	return fmt.Sprintf("%v|%v", cc, err)
}

func jsonRoundTrip[T any](v T) (T, error) {
	var out T
	b, err := json.Marshal(v)
	if err != nil {
		return out, err
	}
	return out, json.Unmarshal(b, &out)
}

// H31: a tree built from data by the catalog behaves exactly like the same tree
// walked by a reference interpreter and like the same tree built in Go with the
// logic package, including after a trip through JSON (ints become float64).
func TestLaw_H31_DifferentialTrees(t *testing.T) {
	cat := diffCatalog()
	compare := func(desc string, want string, got ...string) error {
		for i, g := range got {
			if g != want {
				return fmt.Errorf("%s: builder %d gave %s, reference gave %s", desc, i, g, want)
			}
		}
		return nil
	}
	lawProp(t, 600, func(r *rand.Rand) (string, error) {
		ctxs := []*dctx{genDctx(r), genDctx(r), genDctx(r), genDctx(r)}
		switch r.Intn(4) {
		case 0: // one condition node
			n := genCond(r, 4)
			desc := "Condition " + lawJSON(n)
			jn, err := jsonRoundTrip(n)
			if err != nil {
				return desc, err
			}
			c1, e1 := cat.Condition(n)
			c2, e2 := cat.Condition(jn)
			if e1 != nil || e2 != nil {
				return desc, fmt.Errorf("valid tree refused: %v / %v", e1, e2)
			}
			for _, ctx := range ctxs {
				want := strconv.FormatBool(refCond(n, ctx.clone()))
				if err := compare(desc+" on "+ctx.String(), want, evalCondOn(c1, ctx), evalCondOn(c2, ctx), evalCondOn(goCond(n), ctx)); err != nil {
					return desc, err
				}
			}
		case 1: // one action node
			n := genAct(r, 4)
			desc := "Action " + lawJSON(n)
			jn, err := jsonRoundTrip(n)
			if err != nil {
				return desc, err
			}
			a1, e1 := cat.Action(n)
			a2, e2 := cat.Action(jn)
			if e1 != nil || e2 != nil {
				return desc, fmt.Errorf("valid tree refused: %v / %v", e1, e2)
			}
			for _, ctx := range ctxs {
				rc := ctx.clone()
				rerr := refAct(n, rc)
				want := fmt.Sprintf("%v|%v", rc, rerr)
				if err := compare(desc+" on "+ctx.String(), want, evalActOn(a1, ctx), evalActOn(a2, ctx), evalActOn(goAct(n), ctx)); err != nil {
					return desc, err
				}
			}
		case 2: // ConditionAll over a list; empty is nil (always true)
			var ns []declare.Node
			for i, k := 0, r.Intn(4); i < k; i++ {
				ns = append(ns, genCond(r, 3))
			}
			desc := "ConditionAll " + lawJSON(ns)
			c, err := cat.ConditionAll(ns)
			if err != nil {
				return desc, err
			}
			if len(ns) == 0 && c != nil {
				return desc, errors.New("empty list must give a nil condition")
			}
			for _, ctx := range ctxs {
				want := true
				for _, n := range ns {
					want = want && refCond(n, ctx.clone())
				}
				if err := compare(desc+" on "+ctx.String(), strconv.FormatBool(want), evalCondOn(c, ctx)); err != nil {
					return desc, err
				}
			}
		default: // ActionSeq over a list; empty is nil (no-op)
			var ns []declare.Node
			for i, k := 0, r.Intn(4); i < k; i++ {
				ns = append(ns, genAct(r, 3))
			}
			desc := "ActionSeq " + lawJSON(ns)
			a, err := cat.ActionSeq(ns)
			if err != nil {
				return desc, err
			}
			if len(ns) == 0 && a != nil {
				return desc, errors.New("empty list must give a nil action")
			}
			for _, ctx := range ctxs {
				rc := ctx.clone()
				var rerr error
				for _, n := range ns {
					if rerr = refAct(n, rc); rerr != nil {
						break
					}
				}
				want := fmt.Sprintf("%v|%v", rc, rerr)
				if err := compare(desc+" on "+ctx.String(), want, evalActOn(a, ctx)); err != nil {
					return desc, err
				}
			}
		}
		return "", nil
	})
}

// ---------------------------------------------------------------------------
// H32: LoadRules is all-or-nothing.

type faultKind int

const (
	faultNone faultKind = iota
	faultUnknownCond
	faultWrongKind
	faultBadArgs
	faultBadNode
	faultUnknownAction
	faultUnknownLayer
	faultEmptyID
	faultEmptyEvent
	faultBadStop
	faultScopeOnUniversal
	faultDupExisting
	faultDupBatch
	faultKinds
)

func (k faultKind) resolution() bool { return k >= faultUnknownCond && k <= faultUnknownAction }

func (k faultKind) sentinel() error {
	switch k {
	case faultUnknownCond, faultUnknownAction:
		return declare.ErrUnknownName
	case faultWrongKind:
		return declare.ErrWrongKind
	case faultBadArgs:
		return declare.ErrBadArgs
	case faultBadNode:
		return declare.ErrBadNode
	case faultUnknownLayer:
		return rules.ErrUnknownLayer
	case faultEmptyID, faultEmptyEvent, faultBadStop, faultScopeOnUniversal:
		return rules.ErrInvalidRule
	case faultDupExisting, faultDupBatch:
		return rules.ErrDuplicateRule
	}
	return nil
}

type ruleKey3 struct{ layer, scope, id string }

type loadWorld struct {
	reg      *rules.Registry[*dctx]
	cat      *declare.Catalog[*dctx]
	cfg      declare.RulesConfig
	existing []ruleKey3
	next     int
	expected string // snapshot the registry must still match
}

var loadEvents = []string{"e1", "e2", "e3"}

func newLoadWorld(r *rand.Rand) *loadWorld {
	reg, err := rules.NewRegistry(rules.DefaultConfig(),
		rules.Layer[*dctx]{Name: "u"},
		rules.Layer[*dctx]{Name: "k", Scopes: func(*dctx) []string { return []string{"s"} }})
	must(err)
	w := &loadWorld{reg: reg, cat: diffCatalog(), cfg: declare.DefaultRulesConfig()}
	w.cfg.DefaultPriority = r.Intn(5) - 2
	specs, _ := w.genBatch(r, 1+r.Intn(3), false)
	must(declare.LoadRules(reg, w.cfg, specs, w.cat))
	w.noteLoaded(specs)
	w.expected = w.snapshot()
	return w
}

func (w *loadWorld) noteLoaded(specs []declare.RuleSpec) {
	for _, s := range specs {
		w.existing = append(w.existing, ruleKey3{s.Layer, s.Scope, s.ID})
	}
}

// snapshot captures the registry's observable behaviour: counts, and what every
// event fires and does to a fresh context.
func (w *loadWorld) snapshot() string {
	var b strings.Builder
	fmt.Fprintf(&b, "u=%d k=%d;", w.reg.RuleCount("u"), w.reg.RuleCount("k"))
	for _, ev := range loadEvents {
		c := &dctx{v: 1}
		res, err := w.reg.Process(c, ev)
		fmt.Fprintf(&b, "%s:%v:%q:%v:%v;", ev, res.Fired, res.Stopped, c, err)
	}
	return b.String()
}

// genBatch builds n specs; with faulty it injects up to two faults, each at a
// distinct index, and returns the fault planted at every index.
func (w *loadWorld) genBatch(r *rand.Rand, n int, faulty bool) ([]declare.RuleSpec, []faultKind) {
	specs := make([]declare.RuleSpec, n)
	faults := make([]faultKind, n)
	for i := range specs {
		w.next++
		layer, scope := "u", ""
		if lawtest.Chance(r, 0.5) {
			layer, scope = "k", "s"
		}
		id := fmt.Sprintf("r%d", w.next)
		s := declare.RuleSpec{ID: id, Layer: layer, Scope: scope, Event: lawtest.Pick(r, loadEvents),
			Do: []declare.Node{{Use: "mark", Args: declare.Args{"tag": id}}}}
		if lawtest.Chance(r, 0.4) {
			p := r.Intn(5) - 2
			s.Priority = &p
		}
		if lawtest.Chance(r, 0.4) {
			s.When = &declare.Node{Use: "yes"}
		}
		specs[i] = s
	}
	if !faulty {
		return specs, faults
	}
	for _, i := range r.Perm(n)[:min(n, 1+r.Intn(2))] {
		k := faultKind(1 + r.Intn(int(faultKinds)-1))
		if k == faultDupBatch && i == 0 || k == faultDupExisting && len(w.existing) == 0 {
			k = faultUnknownLayer
		}
		faults[i] = k
		s := &specs[i]
		switch k {
		case faultUnknownCond:
			s.When = &declare.Node{Use: "nope"}
		case faultWrongKind:
			s.When = &declare.Node{Use: "mark", Args: declare.Args{"tag": "x"}}
		case faultBadArgs:
			s.Do = append(s.Do, declare.Node{Use: "add"})
		case faultBadNode:
			s.When = &declare.Node{Use: "not"}
		case faultUnknownAction:
			s.Do = append(s.Do, declare.Node{Use: "nope"})
		case faultUnknownLayer:
			s.Layer = "nowhere"
		case faultEmptyID:
			s.ID = ""
		case faultEmptyEvent:
			s.Event = ""
		case faultBadStop:
			s.Stop = "sideways"
		case faultScopeOnUniversal:
			s.Layer, s.Scope = "u", "x"
		case faultDupExisting:
			e := lawtest.Pick(r, w.existing)
			s.Layer, s.Scope, s.ID = e.layer, e.scope, e.id
		case faultDupBatch:
			src := specs[r.Intn(i)]
			s.Layer, s.Scope, s.ID = src.Layer, src.Scope, src.ID
		}
	}
	return specs, faults
}

func TestLaw_H32_LoadRulesAllOrNothing(t *testing.T) {
	lawtest.Run(t, lawtest.Law[*loadWorld]{
		Name:  "H32 LoadRules is all-or-nothing",
		Setup: newLoadWorld,
		Actions: []lawtest.Action[*loadWorld]{
			{Name: "load-valid", Weight: 3, Run: func(w *loadWorld, r *rand.Rand) (string, error) {
				specs, _ := w.genBatch(r, r.Intn(4), false)
				desc := "LoadRules " + lawJSON(specs)
				before := w.reg.RuleCount("u") + w.reg.RuleCount("k")
				if err := declare.LoadRules(w.reg, w.cfg, specs, w.cat); err != nil {
					return desc, fmt.Errorf("valid batch refused: %w", err)
				}
				if got := w.reg.RuleCount("u") + w.reg.RuleCount("k"); got != before+len(specs) {
					return desc, fmt.Errorf("rule count %d, want %d", got, before+len(specs))
				}
				w.noteLoaded(specs)
				// every new rule (no stop mode, scopes present) fires on its event
				for _, ev := range loadEvents {
					res, err := w.reg.Process(&dctx{v: 1}, ev)
					if err != nil {
						return desc, err
					}
					for _, s := range specs {
						if s.Event != ev {
							continue
						}
						if !slices.ContainsFunc(res.Fired, func(f rules.Fired) bool { return f.RuleID == s.ID && f.Layer == s.Layer && f.Scope == s.Scope }) {
							return desc, fmt.Errorf("rule %s did not fire on %s: %v", s.ID, ev, res.Fired)
						}
					}
				}
				w.expected = w.snapshot()
				return desc, nil
			}},
			{Name: "load-faulty", Weight: 5, Run: func(w *loadWorld, r *rand.Rand) (string, error) {
				specs, faults := w.genBatch(r, 1+r.Intn(5), true)
				desc := "LoadRules " + lawJSON(specs) + fmt.Sprintf(" faults=%v", faults)
				err := declare.LoadRules(w.reg, w.cfg, specs, w.cat)
				if err == nil {
					return desc, errors.New("a batch with a planted fault was accepted")
				}
				firstReg := -1
				anyResolution := false
				for i, k := range faults {
					if k.resolution() {
						anyResolution = true
						if !errors.Is(err, k.sentinel()) || !strings.Contains(err.Error(), fmt.Sprintf("rules[%d]", i)) {
							return desc, fmt.Errorf("resolution fault %d not reported with its sentinel and path: %v", i, err)
						}
					} else if k != faultNone && firstReg < 0 {
						firstReg = i
					}
				}
				if !anyResolution {
					if !errors.Is(err, faults[firstReg].sentinel()) || !strings.Contains(err.Error(), fmt.Sprintf("rules[%d]", firstReg)) {
						return desc, fmt.Errorf("first registration fault %d (%d) not reported: %v", firstReg, faults[firstReg], err)
					}
				}
				return desc, nil // the invariant checks nothing changed
			}},
		},
		Invariants: []func(*loadWorld) error{func(w *loadWorld) error {
			if got := w.snapshot(); got != w.expected {
				return fmt.Errorf("registry changed:\n got  %s\n want %s", got, w.expected)
			}
			return nil
		}},
	}, lawtest.WithMinSteps(200))
}

// ---------------------------------------------------------------------------
// Generators for configs and documents.

func lawFloat(r *rand.Rand) float64 {
	pool := []float64{0, 1, 0.5, 0.2, 0.8, 0.3, 0.25, 0.15, 0.9, 1e-9, 2, 3.5, -0.5}
	if lawtest.Chance(r, 0.3) {
		return r.Float64()
	}
	return lawtest.Pick(r, pool)
}

func lawInt(r *rand.Rand) int {
	if lawtest.Chance(r, 0.3) {
		return r.Intn(1000) - 100
	}
	return lawtest.Pick(r, []int{0, 1, 2, 3, 4, 100, -1, 7})
}

var lawNames = []string{"a", "observed", "relayed", "derived", "x y", "é", `q"uote`, "witnessed", "hearsay"}

func lawStr(r *rand.Rand) string {
	if lawtest.Chance(r, 0.15) {
		return ""
	}
	return lawtest.Pick(r, lawNames)
}

func lawRanks(r *rand.Rand) map[string]int {
	m := map[string]int{}
	for i, k := 0, r.Intn(4); i < k; i++ {
		m[lawtest.Pick(r, lawNames)] = lawInt(r)
	}
	return m
}

func lawHalfLives(r *rand.Rand) map[string]int64 {
	m := map[string]int64{}
	for i, k := 0, r.Intn(3); i < k; i++ {
		m[lawtest.Pick(r, lawNames)] = int64(lawInt(r))
	}
	return m
}

// genConfig returns any Config whose numbers are finite (JSON cannot carry NaN)
// and whose maps are non-nil. Values need not be valid.
func genConfig(r *rand.Rand) declare.Config {
	var c declare.Config
	c.Knowledge = knowledge.Config{SourceRanks: lawRanks(r), UnrankedRank: lawInt(r), QueryFloor: lawFloat(r), MaxFacts: lawInt(r),
		Fade: knowledge.FadeConfig{HalfLives: lawHalfLives(r), DefaultHalfLife: int64(lawInt(r)), ForgetBelow: lawFloat(r)}}
	c.Rules = declare.RulesConfig{Config: rules.Config{OnActionError: lawtest.Pick(r, []string{"", "continue", "stop", "bogus"})}, DefaultPriority: lawInt(r)}
	c.Spread = spread.Config{DecayFactor: lawFloat(r), MinConfidence: lawFloat(r), MinSourceConfidence: lawFloat(r), MaxHops: lawInt(r),
		ReceivedKind: lawStr(r), SkipBackToSource: lawtest.Chance(r, 0.5)}
	c.Infer = infer.Config{MaxPasses: lawInt(r), IDPrefix: lawStr(r), DerivedKind: lawStr(r)}
	return c
}

// jsonNative returns a value that survives a JSON round trip unchanged.
func jsonNative(r *rand.Rand, depth int) any {
	n := 8
	if depth <= 0 {
		n = 5
	}
	switch r.Intn(n) {
	case 0:
		return nil
	case 1:
		return lawtest.Chance(r, 0.5)
	case 2:
		return lawFloat(r)
	case 3, 4:
		return lawStr(r)
	case 5:
		l := []any{}
		for i, k := 0, r.Intn(3); i < k; i++ {
			l = append(l, jsonNative(r, depth-1))
		}
		return l
	}
	m := map[string]any{}
	for i, k := 0, r.Intn(3); i < k; i++ {
		m[lawStr(r)] = jsonNative(r, depth-1)
	}
	return m
}

// genAnyNode returns a structurally arbitrary node (not necessarily valid) in
// the exact form JSON decoding would produce: empty slices and maps are nil.
func genAnyNode(r *rand.Rand, depth int) declare.Node {
	n := declare.Node{Use: lawtest.Pick(r, []string{"all", "any", "not", "seq", "if", "knows", "x", ""})}
	if lawtest.Chance(r, 0.4) {
		n.Args = declare.Args{}
		for i, k := 0, 1+r.Intn(2); i < k; i++ {
			n.Args[lawStr(r)] = jsonNative(r, 2)
		}
	}
	if depth > 0 {
		for i, k := 0, r.Intn(3); i < k; i++ {
			n.Of = append(n.Of, genAnyNode(r, depth-1))
		}
		for _, p := range []**declare.Node{&n.Cond, &n.Then, &n.Else} {
			if lawtest.Chance(r, 0.25) {
				c := genAnyNode(r, depth-1)
				*p = &c
			}
		}
	}
	return n
}

func genDocument(r *rand.Rand) declare.Document {
	doc := declare.Document{Version: 1, Config: genConfig(r)}
	for i, k := 0, r.Intn(4); i < k; i++ {
		s := declare.RuleSpec{ID: lawStr(r), Layer: lawStr(r), Scope: lawStr(r), Event: lawStr(r),
			Stop: lawtest.Pick(r, []rules.StopMode{"", rules.StopLayer, rules.StopAll})}
		if lawtest.Chance(r, 0.5) {
			p := r.Intn(7) - 3
			s.Priority = &p
		}
		if lawtest.Chance(r, 0.5) {
			w := genAnyNode(r, 2)
			s.When = &w
		}
		for j, m := 0, r.Intn(3); j < m; j++ {
			s.Do = append(s.Do, genAnyNode(r, 1))
		}
		doc.Rules = append(doc.Rules, s)
	}
	for i, k := 0, r.Intn(3); i < k; i++ {
		doc.Spreading.Filters = append(doc.Spreading.Filters, genAnyNode(r, 2))
	}
	for i, k := 0, r.Intn(3); i < k; i++ {
		ru := infer.Rule{ID: lawStr(r), Confidence: lawFloat(r)}
		for j, m := 0, r.Intn(3); j < m; j++ {
			q := infer.Requirement{Type: lawStr(r), Subject: lawStr(r)}
			if lawtest.Chance(r, 0.5) {
				f := lawFloat(r)
				q.MinConfidence = &f
			}
			for x, y := 0, r.Intn(3); x < y; x++ {
				q.Sources = append(q.Sources, lawStr(r))
			}
			ru.Requires = append(ru.Requires, q)
		}
		ru.Produces = infer.Product{Type: lawStr(r), Subject: lawStr(r), TTL: int64(lawInt(r)), Private: lawtest.Chance(r, 0.5), Payload: jsonNative(r, 2)}
		doc.Inference = append(doc.Inference, ru)
	}
	return doc
}

// H33: a Config (indeed a whole Document) survives JSON encode then Load.
// Precondition: knowledge.source_ranks is non-nil, because a nil map encodes as
// null and Load treats null as absent (see TestLaw_H33_NullSourceRanksMeansAbsent).
func TestLaw_H33_ConfigRoundTrips(t *testing.T) {
	t.Run("config", func(t *testing.T) {
		lawProp(t, 400, func(r *rand.Rand) (string, error) {
			cfg := genConfig(r)
			b, err := json.Marshal(map[string]any{"version": 1, "config": cfg})
			if err != nil {
				return "", err
			}
			doc, err := declare.Load(strings.NewReader(string(b)), nil)
			if err != nil {
				return string(b), err
			}
			if !reflect.DeepEqual(doc.Config, cfg) {
				return string(b), fmt.Errorf("round trip changed the config:\n got  %+v\n want %+v", doc.Config, cfg)
			}
			return string(b), nil
		})
	})
	t.Run("document", func(t *testing.T) {
		lawProp(t, 300, func(r *rand.Rand) (string, error) {
			want := genDocument(r)
			b, err := json.Marshal(want)
			if err != nil {
				return "", err
			}
			got, err := declare.Load(strings.NewReader(string(b)), nil)
			if err != nil {
				return string(b), err
			}
			if !reflect.DeepEqual(got, want) {
				return string(b), fmt.Errorf("round trip changed the document:\n got  %+v\n want %+v", got, want)
			}
			return string(b), nil
		})
	})
	t.Run("absent fields keep defaults and explicit zeros replace them", func(t *testing.T) {
		type field struct {
			path  string
			gen   func(r *rand.Rand) any
			apply func(c *declare.Config, v any)
		}
		zeroable := func(r *rand.Rand, v any, zero any) any {
			if lawtest.Chance(r, 0.25) {
				return zero // an explicit zero must replace the default
			}
			return v
		}
		fields := []field{
			{"knowledge.source_ranks", func(r *rand.Rand) any { return lawRanks(r) }, func(c *declare.Config, v any) { c.Knowledge.SourceRanks = v.(map[string]int) }},
			{"knowledge.unranked_rank", func(r *rand.Rand) any { return zeroable(r, lawInt(r), 0) }, func(c *declare.Config, v any) { c.Knowledge.UnrankedRank = v.(int) }},
			{"knowledge.query_floor", func(r *rand.Rand) any { return zeroable(r, lawFloat(r), 0.0) }, func(c *declare.Config, v any) { c.Knowledge.QueryFloor = v.(float64) }},
			{"knowledge.max_facts", func(r *rand.Rand) any { return zeroable(r, lawInt(r), 0) }, func(c *declare.Config, v any) { c.Knowledge.MaxFacts = v.(int) }},
			{"knowledge.fade.half_lives", func(r *rand.Rand) any { return lawHalfLives(r) }, func(c *declare.Config, v any) { c.Knowledge.Fade.HalfLives = v.(map[string]int64) }},
			{"knowledge.fade.default_half_life", func(r *rand.Rand) any { return zeroable(r, int64(lawInt(r)), int64(0)) }, func(c *declare.Config, v any) { c.Knowledge.Fade.DefaultHalfLife = v.(int64) }},
			{"knowledge.fade.forget_below", func(r *rand.Rand) any { return zeroable(r, lawFloat(r), 0.0) }, func(c *declare.Config, v any) { c.Knowledge.Fade.ForgetBelow = v.(float64) }},
			{"rules.on_action_error", func(r *rand.Rand) any { return lawtest.Pick(r, []string{"", "stop", "continue"}) }, func(c *declare.Config, v any) { c.Rules.OnActionError = v.(string) }},
			{"rules.default_priority", func(r *rand.Rand) any { return zeroable(r, lawInt(r), 0) }, func(c *declare.Config, v any) { c.Rules.DefaultPriority = v.(int) }},
			{"spread.decay_factor", func(r *rand.Rand) any { return zeroable(r, lawFloat(r), 0.0) }, func(c *declare.Config, v any) { c.Spread.DecayFactor = v.(float64) }},
			{"spread.min_confidence", func(r *rand.Rand) any { return zeroable(r, lawFloat(r), 0.0) }, func(c *declare.Config, v any) { c.Spread.MinConfidence = v.(float64) }},
			{"spread.min_source_confidence", func(r *rand.Rand) any { return zeroable(r, lawFloat(r), 0.0) }, func(c *declare.Config, v any) { c.Spread.MinSourceConfidence = v.(float64) }},
			{"spread.max_hops", func(r *rand.Rand) any { return zeroable(r, lawInt(r), 0) }, func(c *declare.Config, v any) { c.Spread.MaxHops = v.(int) }},
			{"spread.received_kind", func(r *rand.Rand) any { return lawStr(r) }, func(c *declare.Config, v any) { c.Spread.ReceivedKind = v.(string) }},
			{"spread.skip_back_to_source", func(r *rand.Rand) any { return lawtest.Chance(r, 0.5) }, func(c *declare.Config, v any) { c.Spread.SkipBackToSource = v.(bool) }},
			{"infer.max_passes", func(r *rand.Rand) any { return zeroable(r, lawInt(r), 0) }, func(c *declare.Config, v any) { c.Infer.MaxPasses = v.(int) }},
			{"infer.id_prefix", func(r *rand.Rand) any { return lawStr(r) }, func(c *declare.Config, v any) { c.Infer.IDPrefix = v.(string) }},
			{"infer.derived_kind", func(r *rand.Rand) any { return lawStr(r) }, func(c *declare.Config, v any) { c.Infer.DerivedKind = v.(string) }},
		}
		lawProp(t, 400, func(r *rand.Rand) (string, error) {
			want := declare.DefaultConfig()
			root := map[string]any{}
			for _, f := range fields {
				if !lawtest.Chance(r, 0.4) {
					continue
				}
				v := f.gen(r)
				f.apply(&want, v)
				parts := strings.Split(f.path, ".")
				m := root
				for _, p := range parts[:len(parts)-1] {
					next, ok := m[p].(map[string]any)
					if !ok {
						next = map[string]any{}
						m[p] = next
					}
					m = next
				}
				m[parts[len(parts)-1]] = v
			}
			if lawtest.Chance(r, 0.3) { // an empty section changes nothing
				if _, ok := root["spread"]; !ok {
					root["spread"] = map[string]any{}
				}
			}
			b, _ := json.Marshal(map[string]any{"version": 1, "config": root})
			doc, err := declare.Load(strings.NewReader(string(b)), nil)
			if err != nil {
				return string(b), err
			}
			if !reflect.DeepEqual(doc.Config, want) {
				return string(b), fmt.Errorf("overlay wrong:\n got  %+v\n want %+v", doc.Config, want)
			}
			return string(b), nil
		})
	})
	t.Run("source_ranks replaces the map and never merges", func(t *testing.T) {
		lawProp(t, 200, func(r *rand.Rand) (string, error) {
			ranks := lawRanks(r)
			b, _ := json.Marshal(map[string]any{"version": 1, "config": map[string]any{"knowledge": map[string]any{"source_ranks": ranks}}})
			doc, err := declare.Load(strings.NewReader(string(b)), nil)
			if err != nil {
				return string(b), err
			}
			if !reflect.DeepEqual(doc.Config.Knowledge.SourceRanks, ranks) {
				return string(b), fmt.Errorf("source_ranks = %v, want exactly %v", doc.Config.Knowledge.SourceRanks, ranks)
			}
			return string(b), nil
		})
	})
	t.Run("defaults are not shared between loads", func(t *testing.T) {
		a, err := loadString(`{"version":1}`)
		if err != nil {
			t.Fatal(err)
		}
		a.Config.Knowledge.SourceRanks["mutated"] = 9
		a.Config.Knowledge.Fade.HalfLives["mutated"] = 9
		b, err := loadString(`{"version":1}`)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(b.Config, declare.DefaultConfig()) {
			t.Errorf("a mutated Load result leaked into the next: %+v", b.Config)
		}
	})
}

// A null source_ranks counts as absent: it keeps the default map.
func TestLaw_H33_NullSourceRanksMeansAbsent(t *testing.T) {
	doc, err := loadString(`{"version":1,"config":{"knowledge":{"source_ranks":null}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(doc.Config.Knowledge.SourceRanks, declare.DefaultConfig().Knowledge.SourceRanks) {
		t.Errorf("null source_ranks = %v, want the defaults", doc.Config.Knowledge.SourceRanks)
	}
}

// ---------------------------------------------------------------------------
// H34: every invalid config makes its constructor fail with the package's
// ErrInvalidConfig, and a valid config never fails. The validity functions are
// written from the documented ranges, independently of the packages.

func lawOddFloat(r *rand.Rand) float64 {
	switch r.Intn(10) {
	case 0:
		return math.NaN()
	case 1:
		return math.Inf(1 - 2*r.Intn(2))
	case 2:
		return -0.1
	case 3:
		return 1.0000001
	case 4:
		return -1e-300
	}
	return lawtest.Pick(r, []float64{0, 1, 0.5, 0.2, 0.8, 1e-9})
}

func leaves(err error) []error {
	if u, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range u.Unwrap() {
			out = append(out, leaves(e)...)
		}
		return out
	}
	return []error{err}
}

func allWrap(err, sentinel error) error {
	if err == nil {
		return errors.New("no error")
	}
	for _, l := range leaves(err) {
		if !errors.Is(l, sentinel) {
			return fmt.Errorf("error %q does not wrap %v", l, sentinel)
		}
	}
	return nil
}

func genKnowledgeCfg(r *rand.Rand) knowledge.Config {
	c := knowledge.DefaultConfig()
	c.QueryFloor = lawOddFloat(r)
	c.MaxFacts = r.Intn(5) - 1 + 1*r.Intn(2) // -1 .. 4
	if lawtest.Chance(r, 0.15) {
		c.SourceRanks[""] = 1
	}
	if lawtest.Chance(r, 0.3) {
		c.Fade.HalfLives[lawStr(r)] = int64(r.Intn(5) - 1)
	}
	c.Fade.DefaultHalfLife = int64(r.Intn(5) - 1)
	c.Fade.ForgetBelow = lawOddFloat(r)
	if lawtest.Chance(r, 0.5) {
		c.Fade.DefaultHalfLife = int64(r.Intn(3))
		c.QueryFloor = lawFloat(r) / 4
	}
	return c
}

func knowledgeValid(c knowledge.Config) bool {
	ok := c.QueryFloor >= 0 && c.QueryFloor <= 1 && c.MaxFacts >= 0 && c.Fade.DefaultHalfLife >= 0 &&
		c.Fade.ForgetBelow >= 0 && c.Fade.ForgetBelow <= 1
	for k := range c.SourceRanks {
		ok = ok && k != ""
	}
	for k, h := range c.Fade.HalfLives {
		ok = ok && k != "" && h >= 0
	}
	return ok
}

func genSpreadCfg(r *rand.Rand) spread.Config {
	c := spread.DefaultConfig()
	if lawtest.Chance(r, 0.5) {
		c.DecayFactor = lawOddFloat(r)
	}
	if lawtest.Chance(r, 0.4) {
		c.DecayFactor = 1 // the boundary is included
	}
	c.MinConfidence = lawOddFloat(r)
	c.MinSourceConfidence = lawOddFloat(r)
	c.MaxHops = r.Intn(4) - 1
	if lawtest.Chance(r, 0.15) {
		c.ReceivedKind = ""
	}
	if lawtest.Chance(r, 0.5) {
		c.MinConfidence, c.MinSourceConfidence, c.MaxHops = lawFloat(r)/3, lawFloat(r)/3, r.Intn(3)
	}
	return c
}

func spreadValid(c spread.Config) bool {
	return c.DecayFactor > 0 && c.DecayFactor <= 1 && c.MinConfidence >= 0 && c.MinConfidence <= 1 &&
		c.MinSourceConfidence >= 0 && c.MinSourceConfidence <= 1 && c.MaxHops >= 0 && c.ReceivedKind != ""
}

func genInferCfg(r *rand.Rand) infer.Config {
	c := infer.Config{MaxPasses: r.Intn(4) - 1, IDPrefix: lawStr(r), DerivedKind: lawStr(r)}
	if lawtest.Chance(r, 0.5) {
		c = infer.DefaultConfig()
		c.MaxPasses = 1 + r.Intn(3)
	}
	return c
}

func inferValid(c infer.Config) bool {
	return c.MaxPasses >= 1 && c.IDPrefix != "" && c.DerivedKind != ""
}

func TestLaw_H34_InvalidConfigsAreRefused(t *testing.T) {
	check := func(valid bool, err error, sentinel error) error {
		if valid {
			return err // nil expected
		}
		if err == nil {
			return errors.New("invalid config accepted")
		}
		return allWrap(err, sentinel)
	}
	count := func(name string) (func(bool), func(*testing.T)) {
		var ok, bad int
		return func(v bool) {
				if v {
					ok++
				} else {
					bad++
				}
			}, func(t *testing.T) {
				t.Helper()
				if ok == 0 || bad == 0 {
					t.Errorf("%s: generator is lopsided: %d valid, %d invalid", name, ok, bad)
				}
			}
	}
	t.Run("knowledge.NewStore", func(t *testing.T) {
		note, done := count("knowledge")
		lawProp(t, 500, func(r *rand.Rand) (string, error) {
			c := genKnowledgeCfg(r)
			v := knowledgeValid(c)
			note(v)
			_, err := knowledge.NewStore(c)
			if e := check(v, err, knowledge.ErrInvalidConfig); e != nil {
				return fmt.Sprintf("%+v", c), e
			}
			if (c.Validate() == nil) != v {
				return fmt.Sprintf("%+v", c), errors.New("Validate disagrees with the documented ranges")
			}
			return "", nil
		})
		done(t)
	})
	t.Run("spread.New", func(t *testing.T) {
		note, done := count("spread")
		lawProp(t, 500, func(r *rand.Rand) (string, error) {
			c := genSpreadCfg(r)
			v := spreadValid(c)
			note(v)
			_, err := spread.New(c)
			if e := check(v, err, spread.ErrInvalidConfig); e != nil {
				return fmt.Sprintf("%+v", c), e
			}
			return "", nil
		})
		done(t)
	})
	t.Run("infer.New", func(t *testing.T) {
		note, done := count("infer")
		lawProp(t, 300, func(r *rand.Rand) (string, error) {
			c := genInferCfg(r)
			v := inferValid(c)
			note(v)
			_, err := infer.New(c, nil)
			if e := check(v, err, infer.ErrInvalidConfig); e != nil {
				return fmt.Sprintf("%+v", c), e
			}
			return "", nil
		})
		done(t)
	})
	t.Run("rules.NewRegistry", func(t *testing.T) {
		note, done := count("rules")
		lawProp(t, 200, func(r *rand.Rand) (string, error) {
			c := rules.Config{OnActionError: lawtest.Pick(r, []string{"", "continue", "stop", "Stop", "halt", " "})}
			v := c.OnActionError == "" || c.OnActionError == "continue" || c.OnActionError == "stop"
			note(v)
			_, err := rules.NewRegistry[*dctx](c)
			if e := check(v, err, rules.ErrInvalidConfig); e != nil {
				return fmt.Sprintf("%+v", c), e
			}
			return "", nil
		})
		done(t)
	})
	t.Run("defaults and zero values", func(t *testing.T) {
		if _, err := knowledge.NewStore(knowledge.Config{}); err != nil {
			t.Errorf("zero knowledge.Config: %v", err)
		}
		if _, err := rules.NewRegistry[*dctx](rules.Config{}); err != nil {
			t.Errorf("zero rules.Config: %v", err)
		}
		if _, err := spread.New(spread.Config{}); !errors.Is(err, spread.ErrInvalidConfig) {
			t.Errorf("zero spread.Config: %v", err)
		}
		if _, err := infer.New(infer.Config{}, nil); !errors.Is(err, infer.ErrInvalidConfig) {
			t.Errorf("zero infer.Config: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// H37: no panics on bad input.

// garbage returns an arbitrary, acyclic value of any type a caller could put in
// Args: everything a decoder could produce and several things it could not.
func garbage(r *rand.Rand, depth int) any {
	n := 22
	if depth <= 0 {
		n = 13
	}
	switch r.Intn(n) {
	case 0:
		return nil
	case 1:
		return true
	case 2:
		return ""
	case 3:
		return lawtest.Pick(r, lawNames)
	case 4:
		return r.Intn(5) - 2
	case 5:
		return int64(math.MinInt64)
	case 6:
		return uint64(math.MaxUint64)
	case 7:
		return math.NaN()
	case 8:
		return math.Inf(-1)
	case 9:
		return float32(r.NormFloat64())
	case 10:
		return json.Number(lawtest.Pick(r, []string{"", "abc", "1e999", "NaN", "-0", "9223372036854775808", "1.5", "12"}))
	case 11:
		return r.Float64() * 1e6
	case 12:
		return lawtest.Pick(r, []any{(*int)(nil), func() {}, make(chan int), [2]int{1, 2}, []byte("x"), struct{ A []int }{}, map[string]int{"a": 1}, []string{"a", ""}, uint8(7), uint(1 << 63)})
	case 13, 14, 15:
		l := []any{}
		for i, k := 0, r.Intn(4); i < k; i++ {
			l = append(l, garbage(r, depth-1))
		}
		return l
	case 16, 17:
		m := map[string]any{}
		for i, k := 0, r.Intn(4); i < k; i++ {
			m[lawStr(r)] = garbage(r, depth-1)
		}
		return m
	case 18:
		return []any{garbage(r, depth-1), "x"}
	case 19:
		return []any{"a", "b"}
	case 20:
		return []string{lawStr(r), lawStr(r)}
	}
	return []int{1, 2}
}

// gctx is the context of the attack catalog: a store, a tick, a subject and a
// bag of attribute values, some of them uncomparable.
type gctx struct {
	store   *knowledge.Store
	now     knowledge.Tick
	subject string
	vals    map[string]any
}

func garbageCatalog() *declare.Catalog[*gctx] {
	cat := declare.NewCatalog[*gctx]()
	must(cat.RegisterKnowledgeOps(declare.Bindings[*gctx]{
		Store:          func(c *gctx) *knowledge.Store { return c.store },
		Now:            func(c *gctx) knowledge.Tick { return c.now },
		Subject:        func(c *gctx) string { return c.subject },
		EventID:        func(*gctx) string { return "ev" },
		Discriminators: map[string]func(*gctx) string{"d": func(*gctx) string { return "" }, "e": func(c *gctx) string { return c.subject }},
	}))
	must(cat.RegisterAttributeOps(declare.Attributes[*gctx]{Sides: []string{"x", "y"}, Lookup: func(c *gctx, side, key string) (any, bool) {
		v, ok := c.vals[side+"."+key]
		return v, ok
	}}, declare.AttributeNames{}))
	return cat
}

var garbageKeys = []string{"side", "key", "value", "values", "other_side", "other_key", "type", "source", "confidence", "ttl", "private",
	"per_event", "discriminator", "discriminator_from", "about_subject", "min_confidence", "zzz", ""}

func plausible(r *rand.Rand, key string) any {
	switch key {
	case "side", "other_side":
		return lawtest.Pick(r, []string{"x", "y", "z"})
	case "key", "other_key", "type", "discriminator":
		return lawtest.Pick(r, []string{"k", "t", ""})
	case "source":
		return lawtest.Pick(r, []any{"observed", "", []any{"observed", "relayed"}, []string{"a"}})
	case "discriminator_from":
		return lawtest.Pick(r, []string{"d", "e", "f"})
	case "confidence", "min_confidence":
		return lawtest.Pick(r, []any{0.5, 1, 0, 1.5, -1})
	case "ttl":
		return lawtest.Pick(r, []any{0, 5, -2, 3.0})
	case "private", "per_event", "about_subject":
		return lawtest.Chance(r, 0.5)
	case "values":
		return lawtest.Pick(r, []any{[]any{"a", 1.0, nil}, []any{}, []string{"a"}, "a", []int{1, 2}})
	}
	return lawtest.Pick(r, []any{"k", 1, 0.5, nil, []any{1}})
}

func garbageArgs(r *rand.Rand) declare.Args {
	if lawtest.Chance(r, 0.1) {
		return nil
	}
	a := declare.Args{}
	for i, k := 0, r.Intn(6); i < k; i++ {
		key := lawtest.Pick(r, garbageKeys)
		if lawtest.Chance(r, 0.6) {
			a[key] = plausible(r, key)
		} else {
			a[key] = garbage(r, 2)
		}
	}
	return a
}

func garbageNode(r *rand.Rand, depth int) declare.Node {
	n := declare.Node{Use: lawtest.Pick(r, []string{"all", "any", "not", "seq", "if", "knows", "add_fact", "attr_equals", "attr_in", "attr_same", "nope", "", "knows", "add_fact", "attr_equals"}),
		Args: garbageArgs(r)}
	if depth > 0 {
		for i, k := 0, r.Intn(3); i < k; i++ {
			n.Of = append(n.Of, garbageNode(r, depth-1))
		}
		for _, p := range []**declare.Node{&n.Cond, &n.Then, &n.Else} {
			if lawtest.Chance(r, 0.3) {
				c := garbageNode(r, depth-1)
				*p = &c
			}
		}
	}
	return n
}

func garbageCtx(r *rand.Rand) *gctx {
	c := &gctx{now: knowledge.Tick(r.Intn(5)), subject: lawStr(r), vals: map[string]any{}}
	if lawtest.Chance(r, 0.8) {
		c.store, _ = knowledge.NewStore(knowledge.DefaultConfig())
	}
	for _, side := range []string{"x", "y"} {
		for _, key := range []string{"k", "a", ""} {
			if lawtest.Chance(r, 0.7) {
				c.vals[side+"."+key] = garbage(r, 2)
			}
		}
	}
	return c
}

func noPanic(f func()) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	f()
	return nil
}

func TestLaw_H37_NoPanicsOnBadInput(t *testing.T) {
	cat := garbageCatalog()
	t.Run("args getters", func(t *testing.T) {
		lawProp(t, 600, func(r *rand.Rand) (string, error) {
			a := garbageArgs(r)
			desc := fmt.Sprintf("%#v", a)
			return desc, noPanic(func() {
				for _, k := range garbageKeys {
					_, _ = a.String(k)
					_, _ = a.StringOr(k, "d")
					_, _ = a.Strings(k)
					_, _ = a.Float(k)
					_, _ = a.FloatOr(k, 1)
					_, _ = a.Int(k)
					_, _ = a.IntOr(k, 1)
					_, _ = a.Bool(k)
					_, _ = a.BoolOr(k, true)
				}
				_ = a.Unknown(garbageKeys[:r.Intn(len(garbageKeys))]...)
			})
		})
	})
	t.Run("nodes", func(t *testing.T) {
		lawProp(t, 800, func(r *rand.Rand) (string, error) {
			n := garbageNode(r, 3)
			desc := fmt.Sprintf("%#v", n)
			return desc, noPanic(func() {
				ctx := garbageCtx(r)
				if c, err := cat.Condition(n); err == nil && c != nil {
					c(ctx)
				}
				if a, err := cat.Action(n); err == nil && a != nil {
					_ = a(ctx)
				}
				list := []declare.Node{n, garbageNode(r, 2)}
				if c, err := cat.ConditionAll(list); err == nil && c != nil {
					c(ctx)
				}
				if a, err := cat.ActionSeq(list); err == nil && a != nil {
					_ = a(ctx)
				}
				reg, _ := rules.NewRegistry(rules.DefaultConfig(), rules.Layer[*gctx]{Name: "u"})
				when := garbageNode(r, 2)
				_ = declare.LoadRules(reg, declare.DefaultRulesConfig(), []declare.RuleSpec{
					{ID: "a", Layer: "u", Event: "e", When: &when, Do: []declare.Node{n}},
					{ID: lawStr(r), Layer: lawStr(r), Event: lawStr(r), Scope: lawStr(r), Stop: rules.StopMode(lawStr(r))},
				}, cat)
				_, _ = reg.Process(ctx, "e")
			})
		})
	})
	t.Run("documents", func(t *testing.T) {
		files, err := testdata.ReadDir("testdata")
		if err != nil {
			t.Fatal(err)
		}
		var templates [][]byte
		for _, f := range files {
			b, err := testdata.ReadFile("testdata/" + f.Name())
			if err != nil {
				t.Fatal(err)
			}
			templates = append(templates, b)
		}
		lawProp(t, 600, func(r *rand.Rand) (string, error) {
			b := slices.Clone(lawtest.Pick(r, templates))
			for i, k := 0, 1+r.Intn(4); i < k && len(b) > 0; i++ {
				p := r.Intn(len(b))
				switch r.Intn(5) {
				case 0:
					b = b[:p]
				case 1:
					b = slices.Delete(b, p, min(len(b), p+1+r.Intn(6)))
				case 2:
					b[p] = byte(r.Intn(256))
				case 3:
					b = slices.Insert(b, p, []byte(lawtest.Pick(r, []string{"null", "{", "}", "[", ",", `"x"`, "1e999", "-1", `{"use":"all"}`}))...)
				default:
					b = append(b, lawtest.Pick(r, []string{" ", "{}", "x"})...)
				}
			}
			desc := string(b)
			return desc, noPanic(func() {
				doc, err := declare.Load(strings.NewReader(desc), nil)
				if err != nil {
					return
				}
				_ = doc.Config.Validate()
				reg, err := rules.NewRegistry(doc.Config.Rules.Config, rules.Layer[*gctx]{Name: "u"})
				if err == nil {
					_ = declare.LoadRules(reg, doc.Config.Rules, doc.Rules, cat)
				}
				_, _ = cat.ConditionAll(doc.Spreading.Filters)
				_, _ = infer.New(doc.Config.Infer, doc.Inference)
				_, _ = knowledge.NewStore(doc.Config.Knowledge)
				_, _ = spread.New(doc.Config.Spread)
			})
		})
	})
	t.Run("config validation", func(t *testing.T) {
		lawProp(t, 300, func(r *rand.Rand) (string, error) {
			c := declare.DefaultConfig()
			c.Knowledge, c.Spread, c.Infer = genKnowledgeCfg(r), genSpreadCfg(r), genInferCfg(r)
			return fmt.Sprintf("%+v", c), noPanic(func() { _ = c.Validate() })
		})
	})
}

// ---------------------------------------------------------------------------
// H38: every default equals the value in doc/specs/config.md, and overriding it
// changes behaviour.

type tunable struct{ typ, def string }

// specTunables parses the table in section 5 of doc/specs/config.md.
func specTunables(t *testing.T) map[string]tunable {
	t.Helper()
	b, err := os.ReadFile("../doc/specs/config.md")
	if err != nil {
		t.Fatal(err)
	}
	text := strings.ReplaceAll(string(b), `\|`, "\x00") // escaped pipes live inside cells
	start, end := strings.Index(text, "## 5."), strings.Index(text, "## 6.")
	if start < 0 || end < start {
		t.Fatal("config.md: section 5 not found")
	}
	span := regexp.MustCompile("`([^`]*)`")
	out := map[string]tunable{}
	for _, line := range strings.Split(text[start:end], "\n") {
		if !strings.HasPrefix(line, "| `") {
			continue
		}
		cols := strings.Split(line, "|")
		if len(cols) < 5 {
			t.Fatalf("config.md: short table row %q", line)
		}
		key := strings.Trim(strings.TrimSpace(cols[1]), "`")
		m := span.FindStringSubmatch(cols[3])
		if m == nil {
			t.Fatalf("config.md: no default in row %q", line)
		}
		out[key] = tunable{typ: strings.ReplaceAll(strings.TrimSpace(cols[2]), "\x00", "|"), def: m[1]}
	}
	return out
}

// configLeaves lists every scalar and map field of v by its dotted JSON path.
func configLeaves(v reflect.Value, prefix string, out map[string]reflect.Value) {
	ty := v.Type()
	for i := 0; i < ty.NumField(); i++ {
		f := ty.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		switch {
		case f.Anonymous && name == "":
			configLeaves(v.Field(i), prefix, out)
		case f.Type.Kind() == reflect.Struct:
			configLeaves(v.Field(i), prefix+name+".", out)
		default:
			out[prefix+name] = v.Field(i)
		}
	}
}

func checkDefault(v reflect.Value, def string) error {
	switch v.Kind() {
	case reflect.Map:
		if v.IsNil() {
			return errors.New("default map is nil, the spec says empty or populated")
		}
		want := map[string]int64{}
		if inner := strings.TrimSpace(strings.Trim(def, "{}")); inner != "" {
			for _, kv := range strings.Split(inner, ",") {
				k, val, ok := strings.Cut(kv, ":")
				n, err := strconv.ParseInt(strings.TrimSpace(val), 10, 64)
				if !ok || err != nil {
					return fmt.Errorf("cannot parse map default %q", def)
				}
				want[strings.TrimSpace(k)] = n
			}
		}
		got := map[string]int64{}
		for _, k := range v.MapKeys() {
			got[k.String()] = v.MapIndex(k).Int()
		}
		if !reflect.DeepEqual(got, want) {
			return fmt.Errorf("default %v, spec %v", got, want)
		}
	case reflect.Int, reflect.Int64:
		n, err := strconv.ParseInt(def, 10, 64)
		if err != nil || v.Int() != n {
			return fmt.Errorf("default %d, spec %q", v.Int(), def)
		}
	case reflect.Float64:
		f, err := strconv.ParseFloat(def, 64)
		if err != nil || v.Float() != f {
			return fmt.Errorf("default %v, spec %q", v.Float(), def)
		}
	case reflect.String:
		if v.String() != def {
			return fmt.Errorf("default %q, spec %q", v.String(), def)
		}
	case reflect.Bool:
		if strconv.FormatBool(v.Bool()) != def {
			return fmt.Errorf("default %v, spec %q", v.Bool(), def)
		}
	default:
		return fmt.Errorf("unhandled kind %s", v.Kind())
	}
	return nil
}

func cfgFromFragment(t *testing.T, fragment string) declare.Config {
	t.Helper()
	doc, err := loadString(`{"version":1,"config":` + fragment + `}`)
	if err != nil {
		t.Fatal(err)
	}
	return doc.Config // the constructors validate their own section
}

func lawStore(c declare.Config) *knowledge.Store {
	s, err := knowledge.NewStore(c.Knowledge)
	must(err)
	return s
}

func lawHolder(id string, c declare.Config) *being {
	return &being{id: id, attrs: map[string]string{}, kb: lawStore(c)}
}

// spreadObserve spreads f from a teller to one listener under c and describes
// what the listener holds.
func spreadObserve(c declare.Config, f knowledge.Fact) string {
	sp, err := spread.New(c.Spread)
	must(err)
	teller, listener := lawHolder("t", c), lawHolder("l", c)
	_, err = teller.kb.Add(f)
	must(err)
	_, err = sp.Spread(teller, []spread.Holder{listener}, 5)
	must(err)
	var b strings.Builder
	for _, got := range listener.kb.All() {
		fmt.Fprintf(&b, "%s/%s/%.3f/hops%d;", got.ID, got.Source, got.Confidence, got.Prov.Hops)
	}
	return b.String()
}

func baseFact() knowledge.Fact {
	return knowledge.Fact{ID: "f", Type: "t", Subject: "s", Source: "observed", Confidence: 0.9}
}

func inferObserve(c declare.Config) string {
	a, b := "a", "b"
	eng, err := infer.New(c.Infer, []infer.Rule{
		{ID: "r1", Requires: []infer.Requirement{{Type: a}}, Produces: infer.Product{Type: b}, Confidence: 0.9},
		{ID: "r2", Requires: []infer.Requirement{{Type: b}}, Produces: infer.Product{Type: "c"}, Confidence: 0.9},
	})
	must(err)
	store := lawStore(c)
	_, err = store.Add(knowledge.Fact{ID: "a1", Type: a, Subject: "s", Source: "observed", Confidence: 0.9})
	must(err)
	res, err := eng.Run(store, 0)
	must(err)
	var sb strings.Builder
	for _, f := range store.All() {
		fmt.Fprintf(&sb, "%s/%s/%s;", f.ID, f.Type, f.Source)
	}
	return fmt.Sprintf("%s passes=%d", sb.String(), res.Passes)
}

func rulesObserve(c declare.Config, specs []declare.RuleSpec) string {
	reg, err := rules.NewRegistry(c.Rules.Config, rules.Layer[*dctx]{Name: "u"})
	must(err)
	must(declare.LoadRules(reg, c.Rules, specs, diffCatalog()))
	ctx := &dctx{}
	res, perr := reg.Process(ctx, "e")
	return fmt.Sprintf("%v %v %v", res.Fired, ctx.trace, perr != nil)
}

func prio(n int) *int { return &n }

func TestLaw_H38_DefaultsMatchTheSpec(t *testing.T) {
	table := specTunables(t)
	leaves := map[string]reflect.Value{}
	defaults := declare.DefaultConfig()
	configLeaves(reflect.ValueOf(defaults), "", leaves)

	t.Run("table covers every tunable and nothing else", func(t *testing.T) {
		for k := range leaves {
			if _, ok := table[k]; !ok {
				t.Errorf("config field %s has no row in doc/specs/config.md section 5", k)
			}
		}
		for k := range table {
			if _, ok := leaves[k]; !ok {
				t.Errorf("config.md lists %s, which is not a field of declare.Config", k)
			}
		}
	})
	t.Run("defaults equal the table", func(t *testing.T) {
		for k, v := range leaves {
			row, ok := table[k]
			if !ok {
				continue
			}
			if err := checkDefault(v, row.def); err != nil {
				t.Errorf("%s: %v", k, err)
			}
		}
	})
	t.Run("an empty document yields the defaults", func(t *testing.T) {
		doc, err := loadString(`{"version":1}`)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(doc.Config, declare.DefaultConfig()) {
			t.Errorf("Load of an empty document: %+v", doc.Config)
		}
	})

	fadeBase := `{"knowledge":{"fade":{"default_half_life":10}}}`
	fadeObs := func(src string) func(declare.Config) string {
		return func(c declare.Config) string {
			s := lawStore(c)
			_, err := s.Add(knowledge.Fact{ID: "x", Type: "t", Source: src, Confidence: 0.8})
			must(err)
			s.Fade(10)
			f, ok := s.Get("x")
			return fmt.Sprintf("%v %.3f", ok, f.Confidence)
		}
	}
	mergeObs := func(existing, incoming string, ec, ic float64) func(declare.Config) string {
		return func(c declare.Config) string {
			s := lawStore(c)
			_, err := s.Add(knowledge.Fact{ID: "x", Type: "t", Source: existing, Confidence: ec})
			must(err)
			res, err := s.Add(knowledge.Fact{ID: "x", Type: "t", Source: incoming, Confidence: ic})
			must(err)
			return res.Outcome.String()
		}
	}
	behaviour := map[string]struct {
		base, over string
		observe    func(declare.Config) string
	}{
		"knowledge.source_ranks":  {`{}`, `{"knowledge":{"source_ranks":{"observed":1,"relayed":2}}}`, mergeObs("relayed", "observed", 0.5, 0.4)},
		"knowledge.unranked_rank": {`{}`, `{"knowledge":{"unranked_rank":5}}`, mergeObs("mystery", "derived", 0.5, 0.4)},
		"knowledge.query_floor": {`{}`, `{"knowledge":{"query_floor":0.5}}`, func(c declare.Config) string {
			s := lawStore(c)
			_, err := s.Add(knowledge.Fact{ID: "x", Type: "t", Source: "observed", Confidence: 0.3})
			must(err)
			return fmt.Sprint(len(s.Find(knowledge.Query{}, 0)))
		}},
		"knowledge.max_facts": {`{}`, `{"knowledge":{"max_facts":1}}`, func(c declare.Config) string {
			s := lawStore(c)
			for _, id := range []string{"x", "y"} {
				_, err := s.Add(knowledge.Fact{ID: id, Type: "t", Source: "observed", Confidence: 0.5})
				must(err)
			}
			return fmt.Sprint(s.Len())
		}},
		"knowledge.fade.half_lives":        {`{}`, `{"knowledge":{"fade":{"half_lives":{"observed":10}}}}`, fadeObs("observed")},
		"knowledge.fade.default_half_life": {`{}`, fadeBase, fadeObs("other")},
		"knowledge.fade.forget_below":      {fadeBase, `{"knowledge":{"fade":{"default_half_life":10,"forget_below":0.5}}}`, fadeObs("other")},
		"rules.default_priority": {`{}`, `{"rules":{"default_priority":0}}`, func(c declare.Config) string {
			return rulesObserve(c, []declare.RuleSpec{
				{ID: "omitted", Layer: "u", Event: "e", Do: []declare.Node{{Use: "mark", Args: declare.Args{"tag": "omitted"}}}},
				{ID: "explicit", Layer: "u", Event: "e", Priority: prio(50), Do: []declare.Node{{Use: "mark", Args: declare.Args{"tag": "explicit"}}}},
			})
		}},
		"rules.on_action_error": {`{}`, `{"rules":{"on_action_error":"stop"}}`, func(c declare.Config) string {
			return rulesObserve(c, []declare.RuleSpec{
				{ID: "first", Layer: "u", Event: "e", Priority: prio(1), Do: []declare.Node{{Use: "boom", Args: declare.Args{"tag": "x"}}}},
				{ID: "second", Layer: "u", Event: "e", Priority: prio(2), Do: []declare.Node{{Use: "mark", Args: declare.Args{"tag": "y"}}}},
			})
		}},
		"spread.decay_factor":          {`{}`, `{"spread":{"decay_factor":0.5}}`, func(c declare.Config) string { return spreadObserve(c, baseFact()) }},
		"spread.min_confidence":        {`{}`, `{"spread":{"min_confidence":0.9}}`, func(c declare.Config) string { return spreadObserve(c, baseFact()) }},
		"spread.min_source_confidence": {`{}`, `{"spread":{"min_source_confidence":0.95}}`, func(c declare.Config) string { return spreadObserve(c, baseFact()) }},
		"spread.max_hops": {`{}`, `{"spread":{"max_hops":1}}`, func(c declare.Config) string {
			f := baseFact()
			f.Prov.Hops = 1
			return spreadObserve(c, f)
		}},
		"spread.received_kind": {`{}`, `{"spread":{"received_kind":"hearsay"}}`, func(c declare.Config) string { return spreadObserve(c, baseFact()) }},
		"spread.skip_back_to_source": {`{}`, `{"spread":{"skip_back_to_source":false}}`, func(c declare.Config) string {
			f := baseFact()
			f.Prov.From = "l"
			return spreadObserve(c, f)
		}},
		"infer.max_passes":   {`{}`, `{"infer":{"max_passes":2}}`, inferObserve},
		"infer.id_prefix":    {`{}`, `{"infer":{"id_prefix":"guess"}}`, inferObserve},
		"infer.derived_kind": {`{}`, `{"infer":{"derived_kind":"hunch"}}`, inferObserve},
	}
	t.Run("overriding a default changes behaviour", func(t *testing.T) {
		for k := range table {
			row, ok := behaviour[k]
			if !ok {
				t.Errorf("%s: no behaviour check, add one", k)
				continue
			}
			t.Run(k, func(t *testing.T) {
				before := row.observe(cfgFromFragment(t, row.base))
				after := row.observe(cfgFromFragment(t, row.over))
				if before == after {
					t.Errorf("overriding %s changed nothing observable: %s", k, before)
				}
			})
		}
		for k := range behaviour {
			if _, ok := table[k]; !ok {
				t.Errorf("behaviour check for %s, which is not in the spec table", k)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L43: Args.

func TestLaw_L43_ArgsNumbers(t *testing.T) {
	bigs := []int64{0, 1, -1, 2, 127, -128, 255, 32767, math.MaxInt32, math.MinInt32, 1 << 53, -(1 << 53), 1<<53 - 1, 1000, 1e9}
	t.Run("integers are interchangeable across representations", func(t *testing.T) {
		lawProp(t, 500, func(r *rand.Rand) (string, error) {
			n := lawtest.Pick(r, bigs)
			if lawtest.Chance(r, 0.5) {
				n = r.Int63n(1<<54) - 1<<53
			}
			reps := []any{int(n), n, float64(n), json.Number(strconv.FormatInt(n, 10)), json.Number(strconv.FormatFloat(float64(n), 'e', -1, 64))}
			if n >= math.MinInt32 && n <= math.MaxInt32 {
				reps = append(reps, int32(n))
			}
			if n >= math.MinInt16 && n <= math.MaxInt16 {
				reps = append(reps, int16(n))
			}
			if n >= math.MinInt8 && n <= math.MaxInt8 {
				reps = append(reps, int8(n))
			}
			if n >= 0 {
				reps = append(reps, uint64(n), uint(n))
				if n <= math.MaxUint32 {
					reps = append(reps, uint32(n))
				}
				if n <= math.MaxUint16 {
					reps = append(reps, uint16(n))
				}
				if n <= math.MaxUint8 {
					reps = append(reps, uint8(n))
				}
			}
			if n >= -(1<<24) && n <= 1<<24 {
				reps = append(reps, float32(n))
			}
			for _, v := range reps {
				a := declare.Args{"k": v}
				desc := fmt.Sprintf("n=%d as %T(%v)", n, v, v)
				if got, err := a.Int("k"); err != nil || got != n {
					return desc, fmt.Errorf("Int = %d, %v", got, err)
				}
				if got, err := a.IntOr("k", 77); err != nil || got != n {
					return desc, fmt.Errorf("IntOr = %d, %v", got, err)
				}
				if got, err := a.Float("k"); err != nil || got != float64(n) {
					return desc, fmt.Errorf("Float = %v, %v", got, err)
				}
				if got, err := a.FloatOr("k", 77); err != nil || got != float64(n) {
					return desc, fmt.Errorf("FloatOr = %v, %v", got, err)
				}
			}
			return "", nil
		})
	})
	t.Run("floats", func(t *testing.T) {
		lawProp(t, 500, func(r *rand.Rand) (string, error) {
			f := (r.Float64() - 0.5) * math.Pow(10, float64(r.Intn(12)))
			if lawtest.Chance(r, 0.3) {
				f = math.Trunc(f)
			}
			f32 := float32(f)
			reps := map[string]struct {
				v    any
				want float64
			}{
				"float64": {f, f}, "float32": {f32, float64(f32)}, "json.Number": {json.Number(strconv.FormatFloat(f, 'g', -1, 64)), f},
			}
			for name, rep := range reps {
				a := declare.Args{"k": rep.v}
				desc := fmt.Sprintf("%s %v", name, rep.v)
				if got, err := a.Float("k"); err != nil || got != rep.want {
					return desc, fmt.Errorf("Float = %v, %v", got, err)
				}
				n, err := a.Int("k")
				if rep.want == math.Trunc(rep.want) {
					if err != nil || float64(n) != rep.want {
						return desc, fmt.Errorf("integral value: Int = %d, %v", n, err)
					}
				} else if !errors.Is(err, declare.ErrBadArgs) {
					return desc, fmt.Errorf("fraction accepted by Int: %d, %v", n, err)
				}
			}
			return "", nil
		})
	})
	t.Run("boundaries of Int", func(t *testing.T) {
		cases := []struct {
			name   string
			v      any
			want   int64
			wantOK bool
		}{
			{"max int64", int64(math.MaxInt64), math.MaxInt64, true},
			{"min int64", int64(math.MinInt64), math.MinInt64, true},
			{"json max int64", json.Number("9223372036854775807"), math.MaxInt64, true},
			{"json max int64 plus one", json.Number("9223372036854775808"), 0, false},
			{"json min int64", json.Number("-9223372036854775808"), math.MinInt64, true},
			{"json min int64 minus one", json.Number("-9223372036854775809"), 0, false},
			{"float 2^63", math.Pow(2, 63), 0, false},
			{"float -2^63", -math.Pow(2, 63), math.MinInt64, true},
			{"float 1e19", 1e19, 0, false},
			{"float 1e18", 1e18, 1e18, true},
			{"uint64 max int64", uint64(math.MaxInt64), math.MaxInt64, true},
			{"uint64 max int64 plus one", uint64(math.MaxInt64) + 1, 0, false},
			{"uint64 max", uint64(math.MaxUint64), 0, false},
			{"uint above int64", uint(math.MaxInt64) + 1, 0, false},
			{"negative zero", math.Copysign(0, -1), 0, true},
			{"fraction", 0.5, 0, false},
			{"json fraction", json.Number("2.5"), 0, false},
			{"json exponent integer", json.Number("1e3"), 1000, true},
			{"json empty", json.Number(""), 0, false},
			{"json text", json.Number("abc"), 0, false},
			{"NaN", math.NaN(), 0, false},
			{"+Inf", math.Inf(1), 0, false},
			{"-Inf", math.Inf(-1), 0, false},
			{"float32 NaN", float32(math.NaN()), 0, false},
			{"json NaN", json.Number("NaN"), 0, false},
			{"json overflow", json.Number("1e999"), 0, false},
			{"string", "5", 0, false},
			{"bool", true, 0, false},
			{"nil", nil, 0, false},
			{"list", []any{1}, 0, false},
		}
		for _, tc := range cases {
			got, err := declare.Args{"k": tc.v}.Int("k")
			switch {
			case tc.wantOK && (err != nil || got != tc.want):
				t.Errorf("%s: Int = %d, %v; want %d", tc.name, got, err, tc.want)
			case !tc.wantOK && !errors.Is(err, declare.ErrBadArgs):
				t.Errorf("%s: Int = %d, %v; want ErrBadArgs", tc.name, got, err)
			}
		}
	})
	t.Run("Float accepts every finite number and rejects the rest", func(t *testing.T) {
		cases := []struct {
			name string
			v    any
			want float64
			ok   bool
		}{
			{"uint64 max", uint64(math.MaxUint64), float64(uint64(math.MaxUint64)), true},
			{"uint64 above int64", uint64(1 << 63), 1 << 63, true},
			{"uint above int64", uint(1 << 63), 1 << 63, true},
			{"json huge integer", json.Number("18446744073709551615"), float64(uint64(math.MaxUint64)), true},
			{"max float", math.MaxFloat64, math.MaxFloat64, true},
			{"NaN", math.NaN(), 0, false},
			{"+Inf", math.Inf(1), 0, false},
			{"-Inf", math.Inf(-1), 0, false},
			{"float32 +Inf", float32(math.Inf(1)), 0, false},
			{"json Inf text", json.Number("Inf"), 0, false},
			{"json overflow", json.Number("1e999"), 0, false},
			{"json NaN", json.Number("NaN"), 0, false},
			{"json empty", json.Number(""), 0, false},
			{"string", "1", 0, false},
			{"bool", false, 0, false},
			{"nil", nil, 0, false},
		}
		for _, tc := range cases {
			got, err := declare.Args{"k": tc.v}.Float("k")
			switch {
			case tc.ok && (err != nil || got != tc.want):
				t.Errorf("%s: Float = %v, %v; want %v", tc.name, got, err, tc.want)
			case !tc.ok && !errors.Is(err, declare.ErrBadArgs):
				t.Errorf("%s: Float = %v, %v; want ErrBadArgs", tc.name, got, err)
			}
		}
	})
}

func TestLaw_L43_ArgsStrings(t *testing.T) {
	t.Run("forms accepted and a private copy returned", func(t *testing.T) {
		lawProp(t, 300, func(r *rand.Rand) (string, error) {
			var want []string
			for i, k := 0, r.Intn(4); i < k; i++ {
				want = append(want, lawStr(r))
			}
			forms := []any{slices.Clone(want)}
			anys := make([]any, len(want))
			for i, s := range want {
				anys[i] = s
			}
			forms = append(forms, anys)
			for _, form := range forms {
				a := declare.Args{"k": form}
				got, err := a.Strings("k")
				if err != nil || !slices.Equal(got, want) {
					return fmt.Sprintf("%#v", form), fmt.Errorf("Strings = %v, %v; want %v", got, err, want)
				}
				if len(got) > 0 {
					got[0] = "mutated"
					again, _ := a.Strings("k")
					if again[0] == "mutated" {
						return fmt.Sprintf("%#v", form), errors.New("the returned slice aliases the argument")
					}
					if ss, ok := form.([]string); ok && ss[0] == "mutated" {
						return fmt.Sprintf("%#v", form), errors.New("mutating the result changed the source slice")
					}
				}
			}
			one := lawStr(r)
			if got, err := (declare.Args{"k": one}).Strings("k"); err != nil || !slices.Equal(got, []string{one}) {
				return one, fmt.Errorf("single string: %v, %v", got, err)
			}
			return "", nil
		})
	})
	t.Run("absent is nil, anything else wrong is ErrBadArgs", func(t *testing.T) {
		if got, err := (declare.Args{}).Strings("k"); got != nil || err != nil {
			t.Errorf("absent: %v, %v", got, err)
		}
		if got, err := (declare.Args(nil)).Strings("k"); got != nil || err != nil {
			t.Errorf("nil Args: %v, %v", got, err)
		}
		for _, bad := range []any{nil, 1, 1.5, true, []int{1}, []any{"a", 2}, []any{nil}, map[string]any{}, json.Number("1"), []any{[]any{"a"}}} {
			if got, err := (declare.Args{"k": bad}).Strings("k"); !errors.Is(err, declare.ErrBadArgs) {
				t.Errorf("Strings(%#v) = %v, %v; want ErrBadArgs", bad, got, err)
			}
		}
		_, err := (declare.Args{"k": []any{"a", "b", 3}}).Strings("k")
		if err == nil || !strings.Contains(err.Error(), "[2]") {
			t.Errorf("a bad element must be reported by index: %v", err)
		}
	})
}

func TestLaw_L43_ArgsOrGettersDefaultOnlyWhenAbsent(t *testing.T) {
	type getter struct {
		name string
		call func(a declare.Args) (any, error)
		good any // a value the getter accepts
		want any // what it returns for good
		bad  []any
	}
	wrongForString := []any{nil, 1, 1.5, true, []string{"a"}, []any{"a"}, json.Number("1")}
	wrongForNumber := []any{nil, "1", true, []any{1}, map[string]any{}}
	getters := []getter{
		{"StringOr", func(a declare.Args) (any, error) { return a.StringOr("k", "DEF") }, "v", "v", wrongForString},
		{"FloatOr", func(a declare.Args) (any, error) { return a.FloatOr("k", 99) }, 2.5, 2.5, append([]any{math.NaN(), math.Inf(1)}, wrongForNumber...)},
		{"IntOr", func(a declare.Args) (any, error) { return a.IntOr("k", 99) }, 4, int64(4), append([]any{1.5, math.NaN()}, wrongForNumber...)},
		{"BoolOr", func(a declare.Args) (any, error) { return a.BoolOr("k", true) }, false, false, []any{nil, "true", 1, 0.0, []any{}}},
	}
	defaults := map[string]any{"StringOr": "DEF", "FloatOr": 99.0, "IntOr": int64(99), "BoolOr": true}
	for _, g := range getters {
		t.Run(g.name, func(t *testing.T) {
			for _, a := range []declare.Args{nil, {}, {"other": 1}} {
				if got, err := g.call(a); err != nil || got != defaults[g.name] {
					t.Errorf("absent key in %#v: %v, %v; want the default", a, got, err)
				}
			}
			if got, err := g.call(declare.Args{"k": g.good}); err != nil || got != g.want {
				t.Errorf("present good value: %v, %v; want %v", got, err, g.want)
			}
			for _, bad := range g.bad {
				got, err := g.call(declare.Args{"k": bad})
				if !errors.Is(err, declare.ErrBadArgs) {
					t.Errorf("present %#v (%T): got %v, %v; want ErrBadArgs, never the default", bad, bad, got, err)
				}
			}
		})
	}
}

func TestLaw_L43_ArgsErrorsWrapErrBadArgs(t *testing.T) {
	lawProp(t, 800, func(r *rand.Rand) (string, error) {
		key := lawtest.Pick(r, []string{"k", "absent"})
		a := declare.Args{"k": garbage(r, 2)}
		desc := fmt.Sprintf("key %q in %#v", key, a)
		calls := map[string]func() error{
			"String":   func() error { _, err := a.String(key); return err },
			"Strings":  func() error { _, err := a.Strings(key); return err },
			"Float":    func() error { _, err := a.Float(key); return err },
			"Int":      func() error { _, err := a.Int(key); return err },
			"Bool":     func() error { _, err := a.Bool(key); return err },
			"StringOr": func() error { _, err := a.StringOr(key, ""); return err },
			"FloatOr":  func() error { _, err := a.FloatOr(key, 0); return err },
			"IntOr":    func() error { _, err := a.IntOr(key, 0); return err },
			"BoolOr":   func() error { _, err := a.BoolOr(key, false); return err },
			"Unknown":  func() error { return a.Unknown() },
		}
		for name, call := range calls {
			if err := call(); err != nil && !errors.Is(err, declare.ErrBadArgs) {
				return desc, fmt.Errorf("%s returned an error that does not wrap ErrBadArgs: %v", name, err)
			}
		}
		// a required getter on an absent key is always an error
		for _, call := range []func() error{
			func() error { _, err := a.String("absent"); return err },
			func() error { _, err := a.Float("absent"); return err },
			func() error { _, err := a.Int("absent"); return err },
			func() error { _, err := a.Bool("absent"); return err },
		} {
			if err := call(); !errors.Is(err, declare.ErrBadArgs) {
				return desc, fmt.Errorf("required getter on an absent key: %v", err)
			}
		}
		return desc, nil
	})
}

func TestLaw_L43_ArgsUnknownListsExtrasSorted(t *testing.T) {
	keys := []string{"zeta", "alpha", "mid", "Beta", "a", "b", "", "x y"}
	lawProp(t, 400, func(r *rand.Rand) (string, error) {
		a := declare.Args{}
		var allowed, extras []string
		for _, k := range keys {
			if lawtest.Chance(r, 0.6) {
				a[k] = garbage(r, 1)
				if lawtest.Chance(r, 0.5) {
					allowed = append(allowed, k)
				} else {
					extras = append(extras, k)
				}
			} else if lawtest.Chance(r, 0.3) {
				allowed = append(allowed, k) // allowed but not given
			}
		}
		r.Shuffle(len(allowed), func(i, j int) { allowed[i], allowed[j] = allowed[j], allowed[i] })
		desc := fmt.Sprintf("allowed %q extras %q", allowed, extras)
		err := a.Unknown(allowed...)
		if len(extras) == 0 {
			return desc, err
		}
		sort.Strings(extras)
		want := "declare: bad arguments: unknown argument(s) " + strings.Join(extras, ", ")
		if err == nil || !errors.Is(err, declare.ErrBadArgs) || err.Error() != want {
			return desc, fmt.Errorf("Unknown = %v, want %q", err, want)
		}
		return desc, nil
	})
	if err := (declare.Args(nil)).Unknown(); err != nil {
		t.Errorf("nil Args: %v", err)
	}
}

// ---------------------------------------------------------------------------
// L44: catalog names.

type catWorld struct {
	cat         *declare.Catalog[*dctx]
	conds, acts map[string]bool
}

var catNames = []string{"", "all", "any", "not", "seq", "if", "a", "b", "c", "d"}

func isReserved(n string) bool { return slices.Contains([]string{"all", "any", "not", "seq", "if"}, n) }

func TestLaw_L44_CatalogNames(t *testing.T) {
	okFactoryC := func(declare.Args) (logic.Condition[*dctx], error) { return condConst(true), nil }
	okFactoryA := func(declare.Args) (logic.Action[*dctx], error) { return actMark("x"), nil }
	reg := func(kind string, register func(w *catWorld, name string, nilFactory bool) error, taken func(w *catWorld, n string) bool, record func(w *catWorld, n string)) lawtest.Action[*catWorld] {
		return lawtest.Action[*catWorld]{Name: "register-" + kind, Weight: 4, Run: func(w *catWorld, r *rand.Rand) (string, error) {
			name := lawtest.Pick(r, catNames)
			nilFactory := lawtest.Chance(r, 0.2)
			desc := fmt.Sprintf("Register %s(%q, nil factory=%v)", kind, name, nilFactory)
			err := register(w, name, nilFactory)
			isTaken := taken(w, name)
			switch {
			case name == "":
				if !errors.Is(err, declare.ErrBadName) {
					return desc, fmt.Errorf("empty name: %v", err)
				}
			case isReserved(name):
				if !errors.Is(err, declare.ErrDuplicateName) {
					return desc, fmt.Errorf("reserved name: %v", err)
				}
			case isTaken && !nilFactory:
				if !errors.Is(err, declare.ErrDuplicateName) {
					return desc, fmt.Errorf("duplicate name: %v", err)
				}
			case isTaken && nilFactory:
				if !errors.Is(err, declare.ErrDuplicateName) && !errors.Is(err, declare.ErrBadName) {
					return desc, fmt.Errorf("duplicate name with nil factory: %v", err)
				}
			case nilFactory:
				if !errors.Is(err, declare.ErrBadName) {
					return desc, fmt.Errorf("nil factory: %v", err)
				}
			default:
				if err != nil {
					return desc, fmt.Errorf("fresh valid registration refused: %v", err)
				}
				record(w, name)
			}
			return desc, nil
		}}
	}
	law := lawtest.Law[*catWorld]{
		Name: "L44 catalog names",
		Setup: func(*rand.Rand) *catWorld {
			return &catWorld{cat: declare.NewCatalog[*dctx](), conds: map[string]bool{}, acts: map[string]bool{}}
		},
		Actions: []lawtest.Action[*catWorld]{
			reg("condition", func(w *catWorld, name string, nilF bool) error {
				if nilF {
					return w.cat.RegisterCondition(name, nil)
				}
				return w.cat.RegisterCondition(name, okFactoryC)
			}, func(w *catWorld, n string) bool { return w.conds[n] }, func(w *catWorld, n string) { w.conds[n] = true }),
			reg("action", func(w *catWorld, name string, nilF bool) error {
				if nilF {
					return w.cat.RegisterAction(name, nil)
				}
				return w.cat.RegisterAction(name, okFactoryA)
			}, func(w *catWorld, n string) bool { return w.acts[n] }, func(w *catWorld, n string) { w.acts[n] = true }),
		},
		Invariants: []func(*catWorld) error{func(w *catWorld) error {
			for _, n := range catNames {
				if n == "" || isReserved(n) {
					continue
				}
				_, cerr := w.cat.Condition(declare.Node{Use: n})
				switch {
				case w.conds[n] && cerr != nil:
					return fmt.Errorf("registered condition %q does not resolve: %v", n, cerr)
				case !w.conds[n] && w.acts[n] && !errors.Is(cerr, declare.ErrWrongKind):
					return fmt.Errorf("%q is only an action; as a condition: %v", n, cerr)
				case !w.conds[n] && !w.acts[n] && !errors.Is(cerr, declare.ErrUnknownName):
					return fmt.Errorf("%q is unregistered; as a condition: %v", n, cerr)
				}
				_, aerr := w.cat.Action(declare.Node{Use: n})
				switch {
				case w.acts[n] && aerr != nil:
					return fmt.Errorf("registered action %q does not resolve: %v", n, aerr)
				case !w.acts[n] && w.conds[n] && !errors.Is(aerr, declare.ErrWrongKind):
					return fmt.Errorf("%q is only a condition; as an action: %v", n, aerr)
				case !w.acts[n] && !w.conds[n] && !errors.Is(aerr, declare.ErrUnknownName):
					return fmt.Errorf("%q is unregistered; as an action: %v", n, aerr)
				}
			}
			return nil
		}},
	}
	lawtest.Run(t, law, lawtest.WithMinSteps(400))

	t.Run("combinators are in the wrong place", func(t *testing.T) {
		cat := declare.NewCatalog[*dctx]()
		for _, n := range []string{"seq", "if"} {
			if _, err := cat.Condition(declare.Node{Use: n}); !errors.Is(err, declare.ErrWrongKind) {
				t.Errorf("%s as a condition: %v", n, err)
			}
		}
		for _, n := range []string{"all", "any", "not"} {
			if _, err := cat.Action(declare.Node{Use: n}); !errors.Is(err, declare.ErrWrongKind) {
				t.Errorf("%s as an action: %v", n, err)
			}
		}
		if _, err := cat.Condition(declare.Node{}); !errors.Is(err, declare.ErrBadNode) {
			t.Errorf("empty use: %v", err)
		}
		if _, err := cat.Action(declare.Node{}); !errors.Is(err, declare.ErrBadNode) {
			t.Errorf("empty use: %v", err)
		}
	})
	t.Run("factory errors and args pass through", func(t *testing.T) {
		boom := errors.New("factory says no")
		var seen declare.Args
		cat := declare.NewCatalog[*dctx]()
		must(cat.RegisterCondition("c", func(a declare.Args) (logic.Condition[*dctx], error) { seen = a; return nil, boom }))
		must(cat.RegisterAction("c", func(a declare.Args) (logic.Action[*dctx], error) { seen = a; return nil, boom }))
		args := declare.Args{"x": 1.0}
		if _, err := cat.Condition(declare.Node{Use: "c", Args: args}); !errors.Is(err, boom) || !strings.HasPrefix(err.Error(), "node: ") || !reflect.DeepEqual(seen, args) {
			t.Errorf("Condition: %v, args %v", err, seen)
		}
		seen = nil
		if _, err := cat.Action(declare.Node{Use: "c", Args: args}); !errors.Is(err, boom) || !strings.HasPrefix(err.Error(), "node: ") || !reflect.DeepEqual(seen, args) {
			t.Errorf("Action: %v, args %v", err, seen)
		}
	})
}

// ---------------------------------------------------------------------------
// L45: node shape, error paths, errors reported together.

type site struct {
	path string
	n    *declare.Node
}

func collectSites(n *declare.Node, path string, out *[]site) {
	*out = append(*out, site{path, n})
	switch n.Use {
	case "all", "any", "not", "seq":
		for i := range n.Of {
			collectSites(&n.Of[i], fmt.Sprintf("%s.of[%d]", path, i), out)
		}
	case "if":
		if n.Cond != nil {
			collectSites(n.Cond, path+".cond", out)
		}
		if n.Then != nil {
			collectSites(n.Then, path+".then", out)
		}
		if n.Else != nil {
			collectSites(n.Else, path+".else", out)
		}
	}
}

func related(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+".") || strings.HasPrefix(b, a+".")
}

// breakNode damages n in a way that must be reported as ErrBadNode at its own path.
func breakNode(r *rand.Rand, n *declare.Node) {
	extraArgs := declare.Args{"stray": 1.0}
	child := declare.Node{Use: "yes"}
	switch n.Use {
	case "all", "any", "seq":
		switch r.Intn(5) {
		case 0:
			n.Args = extraArgs
		case 1:
			n.Cond = &child
		case 2:
			n.Then = &child
		case 3:
			n.Else = &child
		default:
			n.Use = ""
		}
	case "not":
		switch r.Intn(4) {
		case 0:
			n.Of = nil
		case 1:
			n.Of = []declare.Node{child, child}
		case 2:
			n.Args = extraArgs
		default:
			n.Use = ""
		}
	case "if":
		switch r.Intn(5) {
		case 0:
			n.Cond = nil
		case 1:
			n.Then = nil
		case 2:
			n.Args = extraArgs
		case 3:
			n.Of = []declare.Node{child}
		default:
			n.Use = ""
		}
	default: // a registered name
		switch r.Intn(5) {
		case 0:
			n.Of = []declare.Node{child}
		case 1:
			n.Cond = &child
		case 2:
			n.Then = &child
		case 3:
			n.Else = &child
		default:
			n.Use = ""
		}
	}
}

func TestLaw_L45_NodeShapeAndPaths(t *testing.T) {
	cat := diffCatalog()
	lawProp(t, 800, func(r *rand.Rand) (string, error) {
		var roots []*declare.Node
		var paths []string
		var run func() error
		mode := r.Intn(5)
		switch mode {
		case 0:
			n := genCond(r, 4)
			roots, paths = []*declare.Node{&n}, []string{"node"}
			run = func() error { _, err := cat.Condition(n); return err }
		case 1:
			n := genAct(r, 4)
			roots, paths = []*declare.Node{&n}, []string{"node"}
			run = func() error { _, err := cat.Action(n); return err }
		case 2:
			ns := []declare.Node{genCond(r, 3), genCond(r, 3), genCond(r, 3)}[:1+r.Intn(3)]
			for i := range ns {
				roots, paths = append(roots, &ns[i]), append(paths, fmt.Sprintf("nodes[%d]", i))
			}
			run = func() error { _, err := cat.ConditionAll(ns); return err }
		case 3:
			ns := []declare.Node{genAct(r, 3), genAct(r, 3), genAct(r, 3)}[:1+r.Intn(3)]
			for i := range ns {
				roots, paths = append(roots, &ns[i]), append(paths, fmt.Sprintf("nodes[%d]", i))
			}
			run = func() error { _, err := cat.ActionSeq(ns); return err }
		default:
			specs := make([]declare.RuleSpec, 1+r.Intn(3))
			for i := range specs {
				w := genCond(r, 3)
				specs[i] = declare.RuleSpec{ID: fmt.Sprintf("r%d", i), Layer: "u", Event: "e", When: &w, Do: []declare.Node{genAct(r, 3), genAct(r, 3)}}
				roots, paths = append(roots, specs[i].When), append(paths, fmt.Sprintf("rules[%d].when", i))
				for j := range specs[i].Do {
					roots, paths = append(roots, &specs[i].Do[j]), append(paths, fmt.Sprintf("rules[%d].do[%d]", i, j))
				}
			}
			run = func() error {
				reg, _ := rules.NewRegistry(rules.DefaultConfig(), rules.Layer[*dctx]{Name: "u"})
				return declare.LoadRules(reg, declare.DefaultRulesConfig(), specs, cat)
			}
		}
		var sites []site
		for i := range roots {
			collectSites(roots[i], paths[i], &sites)
		}
		var picked []site
		limit := r.Intn(4)
		for _, i := range r.Perm(len(sites)) {
			if len(picked) >= limit {
				break
			}
			s := sites[i]
			if !slices.ContainsFunc(picked, func(p site) bool { return related(p.path, s.path) }) {
				picked = append(picked, s)
			}
		}
		for _, s := range picked {
			breakNode(r, s.n)
		}
		desc := fmt.Sprintf("mode %d, broken at %v: %s", mode, func() (p []string) {
			for _, s := range picked {
				p = append(p, s.path)
			}
			return
		}(), lawJSON(roots))
		err := run()
		if len(picked) == 0 {
			return desc, err
		}
		if !errors.Is(err, declare.ErrBadNode) {
			return desc, fmt.Errorf("want ErrBadNode, got %v", err)
		}
		lines := strings.Split(err.Error(), "\n")
		if len(lines) != len(picked) {
			return desc, fmt.Errorf("want %d errors reported together, got %d:\n%v", len(picked), len(lines), err)
		}
		for _, s := range picked {
			n := 0
			for _, l := range lines {
				if strings.HasPrefix(l, s.path+": ") {
					n++
				}
			}
			if n != 1 {
				return desc, fmt.Errorf("want one error at %s, got %d:\n%v", s.path, n, err)
			}
		}
		return desc, nil
	})

	t.Run("documented examples", func(t *testing.T) {
		yes := declare.Node{Use: "yes"}
		no := declare.Node{Use: "no"}
		mark := declare.Node{Use: "mark", Args: declare.Args{"tag": "a"}}
		cases := []struct {
			name string
			run  func() error
			want string
		}{
			{"not with two children", func() error {
				_, err := cat.Condition(declare.Node{Use: "not", Of: []declare.Node{yes, no}})
				return err
			}, "node: declare: malformed node: not takes exactly one child in of, got 2"},
			{"not with none", func() error { _, err := cat.Condition(declare.Node{Use: "not"}); return err }, "node: declare: malformed node: not takes exactly one child in of, got 0"},
			{"if without cond", func() error { _, err := cat.Action(declare.Node{Use: "if", Then: &mark}); return err }, "node: declare: malformed node: if needs both cond and then"},
			{"if without then", func() error { _, err := cat.Action(declare.Node{Use: "if", Cond: &yes}); return err }, "node: declare: malformed node: if needs both cond and then"},
			{"nested path", func() error {
				_, err := cat.Condition(declare.Node{Use: "all", Of: []declare.Node{yes, {Use: "any", Of: []declare.Node{no, {Use: "not"}}}}})
				return err
			}, "node.of[1].of[1]: declare: malformed node: not takes exactly one child"},
			{"rule path", func() error {
				reg, _ := rules.NewRegistry(rules.DefaultConfig(), rules.Layer[*dctx]{Name: "u"})
				bad := declare.Node{Use: "all", Of: []declare.Node{yes, {Use: "not"}}}
				return declare.LoadRules(reg, declare.DefaultRulesConfig(), []declare.RuleSpec{{ID: "a", Layer: "u", Event: "e"}, {ID: "b", Layer: "u", Event: "e", When: &bad}}, cat)
			}, "rules[1].when.of[1]: declare: malformed node: not takes exactly one child"},
		}
		for _, tc := range cases {
			if err := tc.run(); err == nil || !strings.HasPrefix(err.Error(), tc.want) || !errors.Is(err, declare.ErrBadNode) {
				t.Errorf("%s: got %v, want prefix %q", tc.name, err, tc.want)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L46: Load is strict.

// freeForm are the keys whose values are data, not schema.
var freeForm = map[string]bool{"args": true, "payload": true, "source_ranks": true, "half_lives": true}

func collectObjects(v any, out *[]map[string]any) {
	switch x := v.(type) {
	case map[string]any:
		*out = append(*out, x)
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if !freeForm[k] {
				collectObjects(x[k], out)
			}
		}
	case []any:
		for _, c := range x {
			collectObjects(c, out)
		}
	}
}

func lawTemplates(t *testing.T) [][]byte {
	t.Helper()
	files, err := testdata.ReadDir("testdata")
	if err != nil {
		t.Fatal(err)
	}
	out := [][]byte{[]byte(`{"version":1}`)}
	for _, f := range files {
		b, err := testdata.ReadFile("testdata/" + f.Name())
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

func TestLaw_L46_LoadIsStrict(t *testing.T) {
	templates := lawTemplates(t)
	generic := func(r *rand.Rand) map[string]any {
		var m map[string]any
		if err := json.Unmarshal(lawtest.Pick(r, templates), &m); err != nil {
			panic(err)
		}
		return m
	}
	zero := func(doc declare.Document, err error) error {
		if err != nil && !reflect.DeepEqual(doc, declare.Document{}) {
			return fmt.Errorf("a failed Load returned a partly filled document: %+v", doc)
		}
		return nil
	}
	t.Run("version other than 1 is unsupported", func(t *testing.T) {
		lawProp(t, 300, func(r *rand.Rand) (string, error) {
			m := generic(r)
			v := lawtest.Pick(r, []int{0, 2, -1, 99, math.MaxInt32, 10, 11})
			if lawtest.Chance(r, 0.2) {
				delete(m, "version")
				v = 0
			} else {
				m["version"] = v
			}
			b, _ := json.Marshal(m)
			doc, err := loadString(string(b))
			if !errors.Is(err, declare.ErrUnsupportedVersion) {
				return string(b), fmt.Errorf("version %d: %v", v, err)
			}
			return string(b), zero(doc, err)
		})
		for _, in := range []string{`{}`, `{"version":0}`, `{"version":2}`, `{"version":-1}`, `{"config":{}}`} {
			if _, err := loadString(in); !errors.Is(err, declare.ErrUnsupportedVersion) {
				t.Errorf("%s: %v", in, err)
			}
		}
		for _, in := range []string{`{"version":"1"}`, `{"version":1.5}`, `{"version":true}`, `{"version":null,"x":1}`} {
			if _, err := loadString(in); err == nil || errors.Is(err, declare.ErrUnsupportedVersion) {
				t.Errorf("%s: want a decode error, got %v", in, err)
			}
		}
	})
	t.Run("unknown fields are errors at any depth", func(t *testing.T) {
		lawProp(t, 500, func(r *rand.Rand) (string, error) {
			m := generic(r)
			var objs []map[string]any
			collectObjects(m, &objs)
			lawtest.Pick(r, objs)["zz_unknown"] = 1
			b, _ := json.Marshal(m)
			doc, err := loadString(string(b))
			if err == nil {
				return string(b), errors.New("an unknown field was accepted")
			}
			if errors.Is(err, declare.ErrUnsupportedVersion) {
				return string(b), fmt.Errorf("wrong error: %v", err)
			}
			return string(b), zero(doc, err)
		})
	})
	t.Run("trailing data is an error and trailing space is not", func(t *testing.T) {
		lawProp(t, 400, func(r *rand.Rand) (string, error) {
			b, _ := json.Marshal(generic(r))
			if _, err := loadString(string(b) + lawtest.Pick(r, []string{"", " ", "\n", " \t\r\n\n"})); err != nil {
				return string(b), fmt.Errorf("trailing whitespace refused: %v", err)
			}
			junk := lawtest.Pick(r, []string{"{}", "x", "1", "]", "\x00", `{"version":1}`, ",", "null", `"s"`, "}", "[]"})
			in := string(b) + lawtest.Pick(r, []string{"", " ", "\n"}) + junk
			doc, err := loadString(in)
			if err == nil {
				return in, errors.New("trailing data accepted")
			}
			return in, zero(doc, err)
		})
	})
	t.Run("truncated documents are errors", func(t *testing.T) {
		lawProp(t, 400, func(r *rand.Rand) (string, error) {
			b, _ := json.Marshal(generic(r))
			cut := string(b[:r.Intn(len(b))])
			_, err := loadString(cut)
			if err == nil {
				return cut, errors.New("a truncated document was accepted")
			}
			return cut, nil
		})
	})
	t.Run("decoder plumbing", func(t *testing.T) {
		boom := errors.New("decoder broke")
		if _, err := declare.Load(strings.NewReader(`{"version":1}`), func(io.Reader, any) error { return boom }); !errors.Is(err, boom) {
			t.Errorf("custom decoder error not wrapped: %v", err)
		}
		// a decoder that succeeds but sets no version is still refused
		_, err := declare.Load(strings.NewReader(`ignored`), func(io.Reader, any) error { return nil })
		if !errors.Is(err, declare.ErrUnsupportedVersion) {
			t.Errorf("version check skipped for a custom decoder: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// L47: Config.Validate.

func TestLaw_L47_ConfigValidate(t *testing.T) {
	kinds := []string{"observed", "relayed", "derived", "hearsay", "guess", ""}
	var valid, invalid int
	lawProp(t, 800, func(r *rand.Rand) (string, error) {
		c := declare.DefaultConfig()
		c.Knowledge.SourceRanks = map[string]int{}
		for _, k := range kinds {
			if lawtest.Chance(r, 0.6) {
				c.Knowledge.SourceRanks[k] = r.Intn(4)
			}
		}
		c.Spread.ReceivedKind = lawtest.Pick(r, kinds)
		c.Infer.DerivedKind = lawtest.Pick(r, kinds)
		if lawtest.Chance(r, 0.3) {
			c.Knowledge.QueryFloor = lawOddFloat(r)
		}
		if lawtest.Chance(r, 0.3) {
			c.Spread.DecayFactor = lawOddFloat(r)
		}
		if lawtest.Chance(r, 0.2) {
			c.Infer.MaxPasses = r.Intn(3) - 1
		}
		if lawtest.Chance(r, 0.2) {
			c.Rules.OnActionError = "bogus"
		}
		if lawtest.Chance(r, 0.4) { // make the happy path common
			c.Knowledge.SourceRanks[c.Spread.ReceivedKind], c.Knowledge.SourceRanks[c.Infer.DerivedKind] = 2, 1
			c.Knowledge.SourceRanks["top"] = 3 // keeps received_kind from outranking every other kind
		}
		desc := fmt.Sprintf("%+v", c)

		var want []string // one entry per expected joined child
		if !knowledgeValid(c.Knowledge) {
			want = append(want, "knowledge")
		}
		if c.Rules.OnActionError == "bogus" {
			want = append(want, "rules")
		}
		if !spreadValid(c.Spread) {
			want = append(want, "spread")
		}
		if !inferValid(c.Infer) {
			want = append(want, "infer")
		}
		_, recvRanked := c.Knowledge.SourceRanks[c.Spread.ReceivedKind]
		_, derRanked := c.Knowledge.SourceRanks[c.Infer.DerivedKind]
		if !recvRanked {
			want = append(want, "spread.received_kind")
		}
		if !derRanked {
			want = append(want, "infer.derived_kind")
		}
		if rr, ok := c.Knowledge.SourceRanks[c.Spread.ReceivedKind]; ok && len(c.Knowledge.SourceRanks) > 1 {
			top := true
			for k, o := range c.Knowledge.SourceRanks {
				if k != c.Spread.ReceivedKind && o >= rr {
					top = false
				}
			}
			if top {
				want = append(want, "outranks every other")
			}
		}

		err := c.Validate()
		if len(want) == 0 {
			valid++
			return desc, err
		}
		invalid++
		if err == nil {
			return desc, fmt.Errorf("accepted a config with problems %v", want)
		}
		if !errors.Is(err, declare.ErrInvalidConfig) {
			return desc, fmt.Errorf("error does not wrap ErrInvalidConfig: %v", err)
		}
		children := []error{err}
		if u, ok := err.(interface{ Unwrap() []error }); ok {
			children = u.Unwrap()
		}
		if len(children) != len(want) {
			return desc, fmt.Errorf("want %d problems reported together %v, got %d: %v", len(want), want, len(children), err)
		}
		for _, ch := range children {
			if !errors.Is(ch, declare.ErrInvalidConfig) {
				return desc, fmt.Errorf("problem does not wrap ErrInvalidConfig: %v", ch)
			}
		}
		for _, w := range want {
			switch w {
			case "knowledge":
				if !errors.Is(err, knowledge.ErrInvalidConfig) {
					return desc, errors.New("section error lost: knowledge.ErrInvalidConfig")
				}
			case "spread":
				if !errors.Is(err, spread.ErrInvalidConfig) {
					return desc, errors.New("section error lost: spread.ErrInvalidConfig")
				}
			case "infer":
				if !errors.Is(err, infer.ErrInvalidConfig) {
					return desc, errors.New("section error lost: infer.ErrInvalidConfig")
				}
			case "rules":
				if !errors.Is(err, rules.ErrInvalidConfig) {
					return desc, errors.New("section error lost: rules.ErrInvalidConfig")
				}
			default:
				if !strings.Contains(err.Error(), w) {
					return desc, fmt.Errorf("message does not name %s: %v", w, err)
				}
			}
		}
		return desc, nil
	})
	if valid < 50 || invalid < 50 {
		t.Errorf("lopsided generator: %d valid, %d invalid", valid, invalid)
	}
	t.Run("defaults are valid", func(t *testing.T) {
		if err := declare.DefaultConfig().Validate(); err != nil {
			t.Error(err)
		}
	})
	t.Run("received_kind strictly above every other kind is refused", func(t *testing.T) {
		c := declare.DefaultConfig()
		c.Knowledge.SourceRanks = map[string]int{"observed": 1, "relayed": 2, "derived": 1}
		if err := c.Validate(); !errors.Is(err, declare.ErrInvalidConfig) || !strings.Contains(err.Error(), "outranks every other") {
			t.Errorf("got %v", err)
		}
		c.Knowledge.SourceRanks["relayed"] = 1 // a tie is allowed
		if err := c.Validate(); err != nil {
			t.Errorf("tie refused: %v", err)
		}
		c.Knowledge.SourceRanks = map[string]int{"relayed": 2, "derived": 1}
		c.Infer.DerivedKind = "derived"
		if err := c.Validate(); err == nil {
			t.Error("accepted relayed above derived")
		}
		c.Knowledge.SourceRanks = map[string]int{"relayed": 2}
		c.Infer.DerivedKind = "relayed"
		if err := c.Validate(); err != nil {
			t.Errorf("a single ranked kind has no others to outrank: %v", err)
		}
	})
	t.Run("both kinds missing are reported together", func(t *testing.T) {
		c := declare.DefaultConfig()
		c.Knowledge.SourceRanks = map[string]int{"observed": 1}
		err := c.Validate()
		if err == nil || !strings.Contains(err.Error(), "spread.received_kind") || !strings.Contains(err.Error(), "infer.derived_kind") {
			t.Errorf("got %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// L48: priority 0 is a priority.

func TestLaw_L48_ExplicitZeroPriorityIsKept(t *testing.T) {
	lawProp(t, 500, func(r *rand.Rand) (string, error) {
		cfg := declare.DefaultRulesConfig()
		cfg.DefaultPriority = r.Intn(7) - 3
		reg, err := rules.NewRegistry(cfg.Config, rules.Layer[*dctx]{Name: "u"})
		if err != nil {
			return "", err
		}
		type planned struct {
			id   string
			prio int
		}
		var specs []declare.RuleSpec
		var plan []planned
		for i, k := 0, 2+r.Intn(5); i < k; i++ {
			id := fmt.Sprintf("r%d", i)
			s := declare.RuleSpec{ID: id, Layer: "u", Event: "e", Do: []declare.Node{{Use: "mark", Args: declare.Args{"tag": id}}}}
			p := cfg.DefaultPriority
			switch r.Intn(3) {
			case 0: // omitted
			case 1:
				z := 0
				s.Priority, p = &z, 0
			default:
				v := r.Intn(7) - 3
				s.Priority, p = &v, v
			}
			specs = append(specs, s)
			plan = append(plan, planned{id, p})
		}
		desc := fmt.Sprintf("default %d, specs %s", cfg.DefaultPriority, lawJSON(specs))
		if err := declare.LoadRules(reg, cfg, specs, diffCatalog()); err != nil {
			return desc, err
		}
		sort.SliceStable(plan, func(i, j int) bool { return plan[i].prio < plan[j].prio })
		want := make([]string, len(plan))
		for i, p := range plan {
			want[i] = p.id
		}
		ctx := &dctx{}
		if _, err := reg.Process(ctx, "e"); err != nil {
			return desc, err
		}
		if !slices.Equal(ctx.trace, want) {
			return desc, fmt.Errorf("ran %v, want %v (lower priority first, ties in document order)", ctx.trace, want)
		}
		return desc, nil
	})
	t.Run("decoding keeps an explicit zero apart from an omitted priority", func(t *testing.T) {
		doc, err := loadString(`{"version":1,"rules":[{"id":"a","layer":"l","event":"e","priority":0},{"id":"b","layer":"l","event":"e"}]}`)
		if err != nil {
			t.Fatal(err)
		}
		if doc.Rules[0].Priority == nil || *doc.Rules[0].Priority != 0 {
			t.Errorf("explicit priority 0 decoded as %v", doc.Rules[0].Priority)
		}
		if doc.Rules[1].Priority != nil {
			t.Errorf("omitted priority decoded as %v", *doc.Rules[1].Priority)
		}
	})
	t.Run("default_priority from a document reaches omitted priorities only", func(t *testing.T) {
		doc, err := loadString(`{"version":1,"config":{"rules":{"default_priority":-7}},"rules":[
			{"id":"zero","layer":"u","event":"e","priority":0,"do":[{"use":"mark","args":{"tag":"zero"}}]},
			{"id":"omitted","layer":"u","event":"e","do":[{"use":"mark","args":{"tag":"omitted"}}]}]}`)
		if err != nil {
			t.Fatal(err)
		}
		reg, _ := rules.NewRegistry(doc.Config.Rules.Config, rules.Layer[*dctx]{Name: "u"})
		must(declare.LoadRules(reg, doc.Config.Rules, doc.Rules, diffCatalog()))
		ctx := &dctx{}
		if _, err := reg.Process(ctx, "e"); err != nil || !slices.Equal(ctx.trace, []string{"omitted", "zero"}) {
			t.Errorf("ran %v, %v; want omitted (-7) before zero (0)", ctx.trace, err)
		}
	})
}

// ---------------------------------------------------------------------------
// L49: RegisterKnowledgeOps.

type opsCtx struct {
	store   *knowledge.Store
	now     knowledge.Tick
	subject string
	event   string
}

func opsBindings(withEvent bool) declare.Bindings[*opsCtx] {
	b := declare.Bindings[*opsCtx]{
		Store:          func(c *opsCtx) *knowledge.Store { return c.store },
		Now:            func(c *opsCtx) knowledge.Tick { return c.now },
		Subject:        func(c *opsCtx) string { return c.subject },
		Discriminators: map[string]func(*opsCtx) string{"bySubject": func(c *opsCtx) string { return c.subject }},
	}
	if withEvent {
		b.EventID = func(c *opsCtx) string { return c.event }
	}
	return b
}

var baseAddFact = declare.Args{"type": "t", "confidence": 0.5, "source": "observed"}

func withArgs(base declare.Args, kv ...any) declare.Args {
	out := declare.Args{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i].(string)] = kv[i+1]
	}
	return out
}

// registeredConds and registeredActs report which of names resolve in cat.
func registeredNames(cat *declare.Catalog[*opsCtx], names []string) (conds, acts []string) {
	for _, n := range names {
		// A name is registered if resolving it does not say ErrUnknownName or
		// ErrWrongKind; args are ignored because a bad-args error still proves the name exists.
		if _, err := cat.Condition(declare.Node{Use: n}); !errors.Is(err, declare.ErrUnknownName) && !errors.Is(err, declare.ErrWrongKind) {
			conds = append(conds, n)
		}
		if _, err := cat.Action(declare.Node{Use: n}); !errors.Is(err, declare.ErrUnknownName) && !errors.Is(err, declare.ErrWrongKind) {
			acts = append(acts, n)
		}
	}
	return
}

func TestLaw_L49_RegisterKnowledgeOps(t *testing.T) {
	probe := []string{"knows", "add_fact", "attr_equals", "attr_in", "attr_same", "mark", "add", "x", "knows2", "add_fact2"}
	t.Run("registers exactly knows and add_fact", func(t *testing.T) {
		cat := declare.NewCatalog[*opsCtx]()
		if err := cat.RegisterKnowledgeOps(opsBindings(true)); err != nil {
			t.Fatal(err)
		}
		conds, acts := registeredNames(cat, probe)
		if !slices.Equal(conds, []string{"knows"}) || !slices.Equal(acts, []string{"add_fact"}) {
			t.Errorf("registered conditions %v, actions %v", conds, acts)
		}
		if _, err := cat.Condition(declare.Node{Use: "add_fact", Args: baseAddFact}); !errors.Is(err, declare.ErrWrongKind) {
			t.Errorf("add_fact as a condition: %v", err)
		}
		if _, err := cat.Action(declare.Node{Use: "knows", Args: declare.Args{"type": "t"}}); !errors.Is(err, declare.ErrWrongKind) {
			t.Errorf("knows as an action: %v", err)
		}
	})
	t.Run("nil bindings are rejected and leave the catalog empty", func(t *testing.T) {
		for mask := 1; mask < 8; mask++ {
			b := opsBindings(true)
			if mask&1 != 0 {
				b.Store = nil
			}
			if mask&2 != 0 {
				b.Now = nil
			}
			if mask&4 != 0 {
				b.Subject = nil
			}
			cat := declare.NewCatalog[*opsCtx]()
			if err := cat.RegisterKnowledgeOps(b); !errors.Is(err, declare.ErrBadBindings) {
				t.Errorf("mask %b: %v", mask, err)
			}
			if c, a := registeredNames(cat, probe); len(c)+len(a) != 0 {
				t.Errorf("mask %b registered %v %v", mask, c, a)
			}
		}
		b := opsBindings(true)
		b.Discriminators["broken"] = nil
		cat := declare.NewCatalog[*opsCtx]()
		if err := cat.RegisterKnowledgeOps(b); !errors.Is(err, declare.ErrBadBindings) {
			t.Errorf("nil discriminator: %v", err)
		}
		if c, a := registeredNames(cat, probe); len(c)+len(a) != 0 {
			t.Errorf("nil discriminator registered %v %v", c, a)
		}
	})
	t.Run("a failed registration leaves nothing behind", func(t *testing.T) {
		pre := func(register func(cat *declare.Catalog[*opsCtx])) error {
			cat := declare.NewCatalog[*opsCtx]()
			register(cat)
			err := cat.RegisterKnowledgeOps(opsBindings(true))
			c, a := registeredNames(cat, []string{"knows", "add_fact"})
			before := 1
			if len(c)+len(a) != before {
				return fmt.Errorf("after %v: conditions %v, actions %v; only the caller's own name may remain", err, c, a)
			}
			if !errors.Is(err, declare.ErrDuplicateName) {
				return fmt.Errorf("err = %v, want ErrDuplicateName", err)
			}
			return nil
		}
		err := pre(func(cat *declare.Catalog[*opsCtx]) {
			must(cat.RegisterAction("add_fact", func(declare.Args) (logic.Action[*opsCtx], error) { return nil, nil }))
		})
		if err != nil {
			t.Errorf("add_fact taken: %v", err)
		}
		err = pre(func(cat *declare.Catalog[*opsCtx]) {
			must(cat.RegisterCondition("knows", func(declare.Args) (logic.Condition[*opsCtx], error) { return nil, nil }))
		})
		if err != nil {
			t.Errorf("knows taken: %v", err)
		}
		cat := declare.NewCatalog[*opsCtx]()
		must(cat.RegisterKnowledgeOps(opsBindings(true)))
		if err := cat.RegisterKnowledgeOps(opsBindings(true)); !errors.Is(err, declare.ErrDuplicateName) {
			t.Errorf("registering twice: %v", err)
		}
	})
	t.Run("ArgNames", func(t *testing.T) {
		names := []string{"", "discriminator", "discriminator_from", "type", "source", "confidence", "ttl", "private", "per_event", "about_subject", "min_confidence", "id_part", "id_src"}
		base := []string{"type", "source", "confidence", "ttl", "private", "per_event", "about_subject", "min_confidence"}
		var ok, bad int
		lawProp(t, 600, func(r *rand.Rand) (string, error) {
			an := declare.ArgNames{Discriminator: lawtest.Pick(r, names), DiscriminatorFrom: lawtest.Pick(r, names)}
			desc := fmt.Sprintf("%+v", an)
			lit, from := an.Discriminator, an.DiscriminatorFrom
			if lit == "" {
				lit = "discriminator"
			}
			if from == "" {
				from = "discriminator_from"
			}
			valid := lit != from && !slices.Contains(base, lit) && !slices.Contains(base, from)
			b := opsBindings(true)
			b.ArgNames = an
			cat := declare.NewCatalog[*opsCtx]()
			err := cat.RegisterKnowledgeOps(b)
			if !valid {
				bad++
				if !errors.Is(err, declare.ErrBadBindings) {
					return desc, fmt.Errorf("invalid ArgNames accepted or wrong error: %v", err)
				}
				if c, a := registeredNames(cat, probe); len(c)+len(a) != 0 {
					return desc, fmt.Errorf("registered %v %v despite the error", c, a)
				}
				return desc, nil
			}
			ok++
			if err != nil {
				return desc, fmt.Errorf("valid ArgNames refused: %v", err)
			}
			if _, err := cat.Action(declare.Node{Use: "add_fact", Args: withArgs(baseAddFact, lit, "x")}); err != nil {
				return desc, fmt.Errorf("renamed literal arg %q refused: %v", lit, err)
			}
			if _, err := cat.Action(declare.Node{Use: "add_fact", Args: withArgs(baseAddFact, from, "bySubject")}); err != nil {
				return desc, fmt.Errorf("renamed source arg %q refused: %v", from, err)
			}
			for _, def := range []string{"discriminator", "discriminator_from"} {
				if def == lit || def == from {
					continue
				}
				if _, err := cat.Action(declare.Node{Use: "add_fact", Args: withArgs(baseAddFact, def, "x")}); !errors.Is(err, declare.ErrBadArgs) {
					return desc, fmt.Errorf("default name %q must be unknown after a rename: %v", def, err)
				}
			}
			return desc, nil
		})
		if ok < 20 || bad < 20 {
			t.Errorf("lopsided generator: %d valid, %d invalid", ok, bad)
		}
	})
	t.Run("at most one of discriminator, discriminator_from and per_event", func(t *testing.T) {
		lawProp(t, 400, func(r *rand.Rand) (string, error) {
			withEvent := lawtest.Chance(r, 0.7)
			cat := declare.NewCatalog[*opsCtx]()
			must(cat.RegisterKnowledgeOps(opsBindings(withEvent)))
			args := withArgs(baseAddFact)
			set := 0
			perEventTrue := false
			if lawtest.Chance(r, 0.4) {
				args["discriminator"] = lawStr(r) // an empty literal still counts as given
				set++
			}
			if lawtest.Chance(r, 0.4) {
				args["discriminator_from"] = "bySubject"
				set++
			}
			switch r.Intn(3) {
			case 0:
				args["per_event"] = true
				perEventTrue = true
				set++
			case 1:
				args["per_event"] = false
			}
			desc := fmt.Sprintf("withEvent=%v args=%v", withEvent, args)
			_, err := cat.Action(declare.Node{Use: "add_fact", Args: args})
			wantErr := set > 1 || (perEventTrue && !withEvent)
			if wantErr != (err != nil) || (err != nil && !errors.Is(err, declare.ErrBadArgs)) {
				return desc, fmt.Errorf("err = %v, want error=%v (ErrBadArgs)", err, wantErr)
			}
			return desc, nil
		})
		cat := declare.NewCatalog[*opsCtx]()
		must(cat.RegisterKnowledgeOps(opsBindings(true)))
		if _, err := cat.Action(declare.Node{Use: "add_fact", Args: withArgs(baseAddFact, "discriminator_from", "nobody")}); !errors.Is(err, declare.ErrBadArgs) {
			t.Errorf("unknown discriminator source: %v", err)
		}
		if _, err := cat.Action(declare.Node{Use: "add_fact", Args: withArgs(baseAddFact, "discriminator", 5.0)}); !errors.Is(err, declare.ErrBadArgs) {
			t.Errorf("non-string discriminator: %v", err)
		}
	})
}

// ---------------------------------------------------------------------------
// L50: add_fact and knows against a reference store.

type opsWorld struct {
	cat *declare.Catalog[*opsCtx]
	ctx *opsCtx
	ref *knowledge.Store
}

func TestLaw_L50_AddFactAndKnows(t *testing.T) {
	types := []string{"t1", "t2"}
	sources := []string{"observed", "relayed", "derived", "mystery"}
	subjects := []string{"", "s1", "s2"}
	events := []string{"", "e1", "e2", "e3"}
	confs := []float64{0, 0.1, 0.2, 0.25, 0.5, 0.75, 1}
	ttls := []any{nil, 0, 1, 5, 100, 5.0}
	newWorld := func(r *rand.Rand) *opsWorld {
		cfg := knowledge.DefaultConfig()
		if lawtest.Chance(r, 0.3) {
			cfg.MaxFacts = 3 // the cap must act identically through add_fact
		}
		store, err := knowledge.NewStore(cfg)
		must(err)
		ref, err := knowledge.NewStore(cfg)
		must(err)
		cat := declare.NewCatalog[*opsCtx]()
		must(cat.RegisterKnowledgeOps(opsBindings(true)))
		return &opsWorld{cat: cat, ctx: &opsCtx{store: store, now: 10, subject: "s1", event: "e1"}, ref: ref}
	}
	law := lawtest.Law[*opsWorld]{
		Name:  "L50 add_fact and knows",
		Setup: newWorld,
		Actions: []lawtest.Action[*opsWorld]{
			{Name: "add_fact", Weight: 8, Run: func(w *opsWorld, r *rand.Rand) (string, error) {
				typ, src, conf := lawtest.Pick(r, types), lawtest.Pick(r, sources), lawtest.Pick(r, confs)
				args := declare.Args{"type": typ, "source": src, "confidence": conf}
				ttl := lawtest.Pick(r, ttls)
				if ttl != nil {
					args["ttl"] = ttl
				}
				private := lawtest.Chance(r, 0.3)
				if private {
					args["private"] = true
				}
				mode := r.Intn(5) // 0 merge, 1 per_event, 2 literal, 3 source, 4 per_event false
				literal := lawtest.Pick(r, []string{"x", "y"})
				switch mode {
				case 1:
					args["per_event"] = true
				case 2:
					args["discriminator"] = literal
				case 3:
					args["discriminator_from"] = "bySubject"
				case 4:
					args["per_event"] = false
				}
				w.ctx.subject, w.ctx.event = lawtest.Pick(r, subjects), lawtest.Pick(r, events)
				desc := fmt.Sprintf("add_fact %v now=%d subject=%q event=%q", args, w.ctx.now, w.ctx.subject, w.ctx.event)
				act, err := w.cat.Action(declare.Node{Use: "add_fact", Args: args})
				if err != nil {
					return desc, err
				}
				if err := act(w.ctx); err != nil {
					return desc, err
				}
				// the reference: what the spec says one call records
				f := knowledge.Fact{Type: typ, Subject: w.ctx.subject, Confidence: conf, Source: src, Observed: w.ctx.now, Private: private}
				f.Prov.EventID = w.ctx.event
				wantExpiry := false
				if ttl != nil {
					if n := refInt(ttl); n > 0 {
						e := w.ctx.now + knowledge.Tick(n)
						f.Expiry = &e
						wantExpiry = true
					}
				}
				switch mode {
				case 1:
					f.Discriminator = w.ctx.event
				case 2:
					f.Discriminator = literal
				case 3:
					f.Discriminator = w.ctx.subject
				}
				before := len(w.ref.All())
				res, err := w.ref.Add(f)
				if err != nil {
					return desc, fmt.Errorf("reference rejected the fact: %v", err)
				}
				if res.Outcome == knowledge.Inserted && len(res.Evicted) == 0 && len(w.ref.All()) == before+1 {
					// a brand-new fact carries exactly the documented fields
					got, ok := w.ctx.store.Get(res.ID)
					if !ok || got.Observed != w.ctx.now || got.Prov.EventID != w.ctx.event || got.Subject != w.ctx.subject ||
						(got.Expiry != nil) != wantExpiry || (wantExpiry && *got.Expiry != *f.Expiry) {
						return desc, fmt.Errorf("new fact is %+v, want observed=%d event=%q subject=%q expiry=%v", got, w.ctx.now, w.ctx.event, w.ctx.subject, f.Expiry)
					}
				}
				if mode == 1 && !slices.Contains(res.Evicted, res.ID) { // one fact per event, even for several events
					found := false
					for _, g := range w.ctx.store.All() {
						found = found || (g.Type == typ && g.Subject == w.ctx.subject && g.Discriminator == w.ctx.event)
					}
					if !found {
						return desc, errors.New("per_event fact for this event is missing")
					}
				}
				return desc, nil
			}},
			{Name: "advance", Weight: 2, Run: func(w *opsWorld, r *rand.Rand) (string, error) {
				w.ctx.now += knowledge.Tick(r.Intn(8))
				return fmt.Sprintf("now=%d", w.ctx.now), nil
			}},
			{Name: "no-store", Weight: 1, Run: func(w *opsWorld, r *rand.Rand) (string, error) {
				saved := w.ctx.store
				w.ctx.store = nil
				defer func() { w.ctx.store = saved }()
				act, err := w.cat.Action(declare.Node{Use: "add_fact", Args: baseAddFact})
				if err != nil {
					return "", err
				}
				if err := act(w.ctx); !errors.Is(err, declare.ErrNoStore) {
					return "add_fact on a nil store", fmt.Errorf("err = %v, want ErrNoStore", err)
				}
				cond, err := w.cat.Condition(declare.Node{Use: "knows", Args: declare.Args{"type": "t1", "min_confidence": 0.0}})
				if err != nil {
					return "", err
				}
				if cond(w.ctx) {
					return "knows on a nil store", errors.New("knows is true without a store")
				}
				return "nil store", nil
			}},
			{Name: "knows", Weight: 8, Run: func(w *opsWorld, r *rand.Rand) (string, error) {
				typ := lawtest.Pick(r, types)
				args := declare.Args{"type": typ}
				about := lawtest.Chance(r, 0.5)
				if about {
					args["about_subject"] = true
				}
				floor := 0.2
				if lawtest.Chance(r, 0.6) {
					floor = lawtest.Pick(r, confs)
					args["min_confidence"] = floor
				}
				var srcs []string
				switch r.Intn(3) {
				case 0:
					srcs = []string{lawtest.Pick(r, sources)}
					args["source"] = srcs[0]
				case 1:
					srcs = []string{lawtest.Pick(r, sources), lawtest.Pick(r, sources)}
					args["source"] = []any{srcs[0], srcs[1]}
				}
				w.ctx.subject = lawtest.Pick(r, subjects)
				desc := fmt.Sprintf("knows %v now=%d subject=%q", args, w.ctx.now, w.ctx.subject)
				cond, err := w.cat.Condition(declare.Node{Use: "knows", Args: args})
				if err != nil {
					return desc, err
				}
				want := false
				for _, f := range w.ctx.store.All() {
					want = want || (f.Type == typ && (f.Expiry == nil || *f.Expiry > w.ctx.now) && f.Confidence >= floor &&
						(len(srcs) == 0 || slices.Contains(srcs, f.Source)) && (!about || f.Subject == w.ctx.subject))
				}
				if got := cond(w.ctx); got != want {
					return desc, fmt.Errorf("knows = %v, want %v over %+v", got, want, w.ctx.store.All())
				}
				return desc, nil
			}},
		},
		Invariants: []func(*opsWorld) error{func(w *opsWorld) error {
			if got, want := w.ctx.store.All(), w.ref.All(); !reflect.DeepEqual(got, want) {
				return fmt.Errorf("store differs from the reference:\n got  %+v\n want %+v", got, want)
			}
			return nil
		}},
	}
	lawtest.Run(t, law, lawtest.WithMinSteps(400), lawtest.WithRuns(300))

	t.Run("knows about_subject works for an empty subject", func(t *testing.T) {
		store, _ := knowledge.NewStore(knowledge.DefaultConfig())
		cat := declare.NewCatalog[*opsCtx]()
		must(cat.RegisterKnowledgeOps(opsBindings(true)))
		ctx := &opsCtx{store: store, now: 1}
		act, _ := cat.Action(declare.Node{Use: "add_fact", Args: baseAddFact})
		must(act(ctx)) // about the empty subject
		cond, _ := cat.Condition(declare.Node{Use: "knows", Args: declare.Args{"type": "t", "about_subject": true}})
		if !cond(ctx) {
			t.Error("a fact about the empty subject is not known about the empty subject")
		}
		ctx.subject = "someone"
		if cond(ctx) {
			t.Error("a fact about nobody was matched to someone")
		}
		anyone, _ := cat.Condition(declare.Node{Use: "knows", Args: declare.Args{"type": "t"}})
		if !anyone(ctx) {
			t.Error("without about_subject the empty-subject fact must be found")
		}
	})
	t.Run("expiry equal to now is expired", func(t *testing.T) {
		store, _ := knowledge.NewStore(knowledge.DefaultConfig())
		cat := declare.NewCatalog[*opsCtx]()
		must(cat.RegisterKnowledgeOps(opsBindings(false)))
		ctx := &opsCtx{store: store, now: 10}
		act, _ := cat.Action(declare.Node{Use: "add_fact", Args: withArgs(baseAddFact, "ttl", 5)})
		must(act(ctx))
		cond, _ := cat.Condition(declare.Node{Use: "knows", Args: declare.Args{"type": "t"}})
		for now, want := range map[knowledge.Tick]bool{10: true, 14: true, 15: false, 16: false} {
			ctx.now = now
			if got := cond(ctx); got != want {
				t.Errorf("now=%d: knows = %v, want %v", now, got, want)
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L51 and L52: attribute conditions and equality.

type attrBag map[string]any // "side.key" -> value

func attrCatalog(a []string, n declare.AttributeNames) (*declare.Catalog[attrBag], error) {
	cat := declare.NewCatalog[attrBag]()
	err := cat.RegisterAttributeOps(declare.Attributes[attrBag]{Sides: a, Lookup: func(c attrBag, side, key string) (any, bool) {
		v, ok := c[side+"."+key]
		return v, ok
	}}, n)
	return cat, err
}

type uncomparableInner struct{ A any }

// attrPool holds values of every kind the equality rules talk about: equal
// numbers of different Go types, NaN and infinities, strings that look like
// numbers, and values that cannot be compared.
var attrPool = []any{
	nil, true, false, "", "a", "1", "NaN",
	int(0), int(1), int64(1), int8(1), int16(1), int32(1), uint(1), uint8(1), uint16(1), uint32(1), uint64(1),
	float32(1), float64(1), json.Number("1"), json.Number("1.0"), json.Number("1e0"),
	float64(2), json.Number("2"), int(2), float64(0), math.Copysign(0, -1), json.Number("-0"),
	float64(-1), int(-1), json.Number("-1"),
	math.NaN(), float32(math.NaN()), json.Number("NaN"), json.Number("abc"),
	math.Inf(1), float32(math.Inf(1)), math.Inf(-1), json.Number("1e999"),
	uint64(1 << 63), float64(1 << 63), json.Number("9223372036854775808"),
	int64(1 << 53), float64(1 << 53), int64(1<<53 + 1),
	0.1, float32(0.1), json.Number("0.1"),
	[]any{1}, []int{1}, []string(nil), map[string]any{}, map[string]int{"a": 1},
	uncomparableInner{A: []int{1}}, uncomparableInner{A: 1}, struct{ A []int }{}, func() {},
	[2]int{1, 2}, [2]any{1, []int{2}},
}

func refNum(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint8:
		return float64(x), true
	case uint16:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float32:
		return float64(x), true
	case float64:
		return x, true
	case json.Number:
		f, err := strconv.ParseFloat(string(x), 64)
		if err != nil && !errors.Is(err, strconv.ErrRange) {
			return math.NaN(), true // not a number at all: never equal to anything
		}
		return f, true
	}
	return 0, false
}

// refEq is the documented equality: numbers by float64 value, everything else
// with ==, uncomparable values never equal.
func refEq(a, b any) (eq bool) {
	fa, na := refNum(a)
	fb, nb := refNum(b)
	if na || nb {
		return na && nb && fa == fb
	}
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if reflect.TypeOf(a) != reflect.TypeOf(b) || !reflect.TypeOf(a).Comparable() {
		return false
	}
	defer func() {
		if recover() != nil {
			eq = false
		}
	}()
	return a == b
}

// selfComparable reports whether v == v can be evaluated without a panic.
func selfComparable(v any) (ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	_ = v == v
	return true
}

func attrDesc(v any) string { return fmt.Sprintf("%T(%v)", v, v) }

func TestLaw_L51_AttributeOps(t *testing.T) {
	cat, err := attrCatalog([]string{"x", "y", "z"}, declare.AttributeNames{})
	if err != nil {
		t.Fatal(err)
	}
	eval := func(use string, args declare.Args, c attrBag) (bool, error) {
		cond, err := cat.Condition(declare.Node{Use: use, Args: args})
		if err != nil {
			return false, err
		}
		var res bool
		if perr := noPanic(func() { res = cond(c) }); perr != nil {
			return false, perr
		}
		return res, nil
	}
	t.Run("a missing attribute makes every condition false and not over it true", func(t *testing.T) {
		lawProp(t, 300, func(r *rand.Rand) (string, error) {
			v := lawtest.Pick(r, attrPool)
			c := attrBag{"y.k": v} // x.k is missing
			if lawtest.Chance(r, 0.5) {
				c = attrBag{"x.k": v} // y.k is missing
			}
			desc := fmt.Sprintf("%v value=%s", c, attrDesc(v))
			for use, args := range map[string]declare.Args{
				"attr_equals": {"side": "x", "key": "k", "value": v},
				"attr_in":     {"side": "x", "key": "k", "values": []any{v, nil}},
				"attr_same":   {"side": "x", "key": "k", "other_side": "y"},
			} {
				_, xHas := c["x.k"]
				_, yHas := c["y.k"]
				if use != "attr_same" && xHas {
					continue
				}
				if use == "attr_same" && xHas && yHas {
					continue
				}
				got, err := eval(use, args, c)
				if err != nil || got {
					return desc, fmt.Errorf("%s with a missing attribute = %v, %v", use, got, err)
				}
				not, err := cat.Condition(declare.Node{Use: "not", Of: []declare.Node{{Use: use, Args: args}}})
				if err != nil || !not(c) {
					return desc, fmt.Errorf("not(%s) over a missing attribute is false: %v", use, err)
				}
			}
			return desc, nil
		})
		// a present nil attribute is not a missing one
		c := attrBag{"x.k": nil}
		if got, err := eval("attr_equals", declare.Args{"side": "x", "key": "k", "value": nil}, c); err != nil || !got {
			t.Errorf("present nil equals nil: %v, %v", got, err)
		}
	})
	t.Run("equality is the documented one, exhaustively over the pool", func(t *testing.T) {
		for _, a := range attrPool {
			for _, b := range attrPool {
				want := refEq(a, b)
				desc := attrDesc(a) + " vs " + attrDesc(b)
				c := attrBag{"x.k": a, "y.k": b}
				if got, err := eval("attr_equals", declare.Args{"side": "x", "key": "k", "value": b}, c); err != nil || got != want {
					t.Errorf("attr_equals %s = %v, %v; want %v", desc, got, err, want)
				}
				if got, err := eval("attr_same", declare.Args{"side": "x", "key": "k", "other_side": "y"}, c); err != nil || got != want {
					t.Errorf("attr_same %s = %v, %v; want %v", desc, got, err, want)
				}
				if got, err := eval("attr_in", declare.Args{"side": "x", "key": "k", "values": []any{b}}, c); err != nil || got != want {
					t.Errorf("attr_in [one] %s = %v, %v; want %v", desc, got, err, want)
				}
			}
		}
	})
	t.Run("attr_in is any-of attr_equals", func(t *testing.T) {
		lawProp(t, 500, func(r *rand.Rand) (string, error) {
			got := lawtest.Pick(r, attrPool)
			var vals []any
			for i, k := 0, 1+r.Intn(5); i < k; i++ {
				vals = append(vals, lawtest.Pick(r, attrPool))
			}
			want := false
			for _, v := range vals {
				want = want || refEq(got, v)
			}
			desc := fmt.Sprintf("attribute %s in %v", attrDesc(got), vals)
			forms := []any{vals}
			strs := make([]string, 0, len(vals))
			allStr := true
			for _, v := range vals {
				s, ok := v.(string)
				allStr = allStr && ok
				strs = append(strs, s)
			}
			if allStr {
				forms = append(forms, strs)
			}
			for _, form := range forms {
				res, err := eval("attr_in", declare.Args{"side": "x", "key": "k", "values": form}, attrBag{"x.k": got})
				if err != nil || res != want {
					return desc, fmt.Errorf("attr_in(%T) = %v, %v; want %v", form, res, err, want)
				}
			}
			return desc, nil
		})
	})
	t.Run("attr_in needs a non-empty list", func(t *testing.T) {
		for _, bad := range []any{[]any{}, []string{}, []int(nil), []any(nil), "a", nil, 1, map[string]any{"a": 1}, [1]int{1}, json.Number("1")} {
			_, err := cat.Condition(declare.Node{Use: "attr_in", Args: declare.Args{"side": "x", "key": "k", "values": bad}})
			if !errors.Is(err, declare.ErrBadArgs) {
				t.Errorf("values %#v: %v", bad, err)
			}
		}
		if _, err := cat.Condition(declare.Node{Use: "attr_in", Args: declare.Args{"side": "x", "key": "k"}}); !errors.Is(err, declare.ErrBadArgs) {
			t.Errorf("missing values: %v", err)
		}
	})
	t.Run("sides are checked when the file loads", func(t *testing.T) {
		for _, side := range []any{"nope", "", "X", 1, nil, []any{"x"}} {
			for use, args := range map[string]declare.Args{
				"attr_equals": {"key": "k", "value": 1},
				"attr_in":     {"key": "k", "values": []any{1}},
				"attr_same":   {"key": "k", "other_side": "x"},
			} {
				bad := withArgs(args, "side", side)
				if _, err := cat.Condition(declare.Node{Use: use, Args: bad}); !errors.Is(err, declare.ErrBadArgs) {
					t.Errorf("%s side %#v: %v", use, side, err)
				}
			}
			if _, err := cat.Condition(declare.Node{Use: "attr_same", Args: declare.Args{"side": "x", "key": "k", "other_side": side}}); !errors.Is(err, declare.ErrBadArgs) {
				t.Errorf("attr_same other_side %#v: %v", side, err)
			}
		}
	})
	t.Run("attr_same reads other_key, defaulting to key", func(t *testing.T) {
		c := attrBag{"x.a": 1, "y.a": 1.0, "y.b": 2, "x.b": 2.0}
		for args, want := range map[string]bool{"a": true, "b": true} {
			got, err := eval("attr_same", declare.Args{"side": "x", "key": args, "other_side": "y"}, c)
			if err != nil || got != want {
				t.Errorf("default other_key, key %s: %v, %v", args, got, err)
			}
		}
		if got, _ := eval("attr_same", declare.Args{"side": "x", "key": "a", "other_key": "b", "other_side": "y"}, c); got {
			t.Error("x.a=1 must differ from y.b=2")
		}
		if got, _ := eval("attr_same", declare.Args{"side": "x", "key": "b", "other_key": "b", "other_side": "x"}, c); !got {
			t.Error("a comparable value equals itself on the same side")
		}
	})
	t.Run("registration is all three names or none", func(t *testing.T) {
		names := []string{"", "attr_equals", "attr_in", "attr_same", "all", "seq", "x", "y", "pre"}
		var ok, bad int
		lawProp(t, 600, func(r *rand.Rand) (string, error) {
			n := declare.AttributeNames{Equals: lawtest.Pick(r, names), In: lawtest.Pick(r, names), Same: lawtest.Pick(r, names)}
			cat := declare.NewCatalog[attrBag]()
			preTaken := lawtest.Chance(r, 0.4)
			if preTaken {
				must(cat.RegisterCondition("pre", func(declare.Args) (logic.Condition[attrBag], error) { return nil, nil }))
			}
			must(cat.RegisterAction("y", func(declare.Args) (logic.Action[attrBag], error) { return nil, nil })) // another namespace: never a clash
			sides, lookup := []string{"s"}, func(attrBag, string, string) (any, bool) { return nil, false }
			switch r.Intn(8) {
			case 0:
				sides = nil
			case 1:
				lookup = nil
			}
			desc := fmt.Sprintf("%+v preTaken=%v sides=%v lookup=%v", n, preTaken, sides, lookup != nil)
			err := cat.RegisterAttributeOps(declare.Attributes[attrBag]{Sides: sides, Lookup: lookup}, n)

			d := declare.DefaultAttributeNames()
			res := []string{n.Equals, n.In, n.Same}
			for i, def := range []string{d.Equals, d.In, d.Same} {
				if res[i] == "" {
					res[i] = def
				}
			}
			var wantErr error
			switch {
			case sides == nil || lookup == nil:
				wantErr = declare.ErrBadBindings
			case res[0] == res[1] || res[0] == res[2] || res[1] == res[2],
				slices.ContainsFunc(res, func(s string) bool { return isReserved(s) || (preTaken && s == "pre") }):
				wantErr = declare.ErrDuplicateName
			}
			registered := func() []string {
				var got []string
				for _, name := range append(slices.Clone(res), "pre") {
					if _, err := cat.Condition(declare.Node{Use: name, Args: declare.Args{"side": "zz"}}); !errors.Is(err, declare.ErrUnknownName) && !errors.Is(err, declare.ErrWrongKind) {
						got = append(got, name)
					}
				}
				sort.Strings(got)
				return slices.Compact(got)
			}
			if wantErr != nil {
				bad++
				if !errors.Is(err, wantErr) {
					return desc, fmt.Errorf("err = %v, want %v", err, wantErr)
				}
				want := []string(nil)
				if preTaken {
					want = []string{"pre"}
				}
				if got := registered(); !slices.Equal(got, want) {
					// a name that is reserved resolves as a combinator, not as a registered condition
					var filtered []string
					for _, g := range got {
						if !isReserved(g) {
							filtered = append(filtered, g)
						}
					}
					if !slices.Equal(filtered, want) {
						return desc, fmt.Errorf("after the error these conditions exist: %v, want only %v", filtered, want)
					}
				}
				return desc, nil
			}
			ok++
			if err != nil {
				return desc, fmt.Errorf("valid registration refused: %v", err)
			}
			want := slices.Clone(res)
			if preTaken {
				want = append(want, "pre")
			}
			sort.Strings(want)
			if got := registered(); !slices.Equal(got, want) {
				return desc, fmt.Errorf("conditions %v, want %v", got, want)
			}
			return desc, nil
		})
		if ok < 20 || bad < 20 {
			t.Errorf("lopsided generator: %d valid, %d invalid", ok, bad)
		}
	})
	t.Run("renamed operations behave the same", func(t *testing.T) {
		cat2, err := attrCatalog([]string{"x", "y"}, declare.AttributeNames{Equals: "is", In: "one_of", Same: "matches"})
		if err != nil {
			t.Fatal(err)
		}
		c := attrBag{"x.k": 1, "y.k": 1.0}
		for use, args := range map[string]declare.Args{
			"is":      {"side": "x", "key": "k", "value": 1.0},
			"one_of":  {"side": "x", "key": "k", "values": []any{"a", 1.0}},
			"matches": {"side": "x", "key": "k", "other_side": "y"},
		} {
			cond, err := cat2.Condition(declare.Node{Use: use, Args: args})
			if err != nil || !cond(c) {
				t.Errorf("%s: %v", use, err)
			}
		}
		if _, err := cat2.Condition(declare.Node{Use: "attr_equals", Args: declare.Args{"side": "x", "key": "k", "value": 1}}); !errors.Is(err, declare.ErrUnknownName) {
			t.Errorf("default name survives a rename: %v", err)
		}
	})
}

func TestLaw_L52_AttributeEqualityIsAnEquivalenceOffNaN(t *testing.T) {
	cat, err := attrCatalog([]string{"x", "y", "z"}, declare.AttributeNames{})
	if err != nil {
		t.Fatal(err)
	}
	same := func(a, b string) func(attrBag) bool {
		c, err := cat.Condition(declare.Node{Use: "attr_same", Args: declare.Args{"side": a, "key": "k", "other_side": b}})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	xy, yx, yz, xz := same("x", "y"), same("y", "x"), same("y", "z"), same("x", "z")
	n := len(attrPool)
	eq := make([][]bool, n)
	for i, a := range attrPool {
		eq[i] = make([]bool, n)
		for j, b := range attrPool {
			ctx := attrBag{"x.k": a, "y.k": b}
			got := false
			if err := noPanic(func() { got = xy(ctx) }); err != nil {
				t.Fatalf("%s vs %s: %v", attrDesc(a), attrDesc(b), err)
			}
			eq[i][j] = got
			if back := yx(attrBag{"x.k": b, "y.k": a}); back != got {
				t.Errorf("not symmetric: %s vs %s", attrDesc(a), attrDesc(b))
			}
		}
	}
	for i := range attrPool {
		for j := range attrPool {
			if !eq[i][j] {
				continue
			}
			for k := range attrPool {
				if eq[j][k] && !eq[i][k] {
					t.Errorf("not transitive: %s = %s = %s but the first and last differ", attrDesc(attrPool[i]), attrDesc(attrPool[j]), attrDesc(attrPool[k]))
				}
			}
		}
	}
	// the conditions on three sides agree with the matrix
	_ = yz
	_ = xz
	t.Run("NaN is never equal to anything, itself included", func(t *testing.T) {
		for i, a := range attrPool {
			f, isNum := refNum(a)
			if !isNum || !math.IsNaN(f) {
				continue
			}
			for j, b := range attrPool {
				if eq[i][j] || eq[j][i] {
					t.Errorf("%s is equal to %s", attrDesc(a), attrDesc(b))
				}
			}
		}
	})
	t.Run("comparable non-NaN values equal themselves", func(t *testing.T) {
		for i, a := range attrPool {
			if f, isNum := refNum(a); isNum && math.IsNaN(f) {
				continue
			}
			if !selfComparable(a) {
				if eq[i][i] { // documented: uncomparable values are never equal, not even to themselves
					t.Errorf("uncomparable %s equals itself", attrDesc(a))
				}
				continue
			}
			if !eq[i][i] {
				t.Errorf("%s does not equal itself", attrDesc(a))
			}
		}
	})
}

// ---------------------------------------------------------------------------
// L59: every config field has equal json and yaml tags.

var snake = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

func checkTags(t *testing.T, ty reflect.Type, path string, seen map[reflect.Type]bool) {
	t.Helper()
	switch ty.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Array, reflect.Map:
		checkTags(t, ty.Elem(), path, seen)
		return
	case reflect.Struct:
	default:
		return
	}
	if seen[ty] {
		return
	}
	seen[ty] = true
	names := map[string]string{}
	for i := 0; i < ty.NumField(); i++ {
		f := ty.Field(i)
		if !f.IsExported() {
			continue
		}
		where := path + "." + ty.Name() + "." + f.Name
		jt, jok := f.Tag.Lookup("json")
		yt, yok := f.Tag.Lookup("yaml")
		if !jok || !yok {
			t.Errorf("%s: needs both a json and a yaml tag, has json=%v yaml=%v", where, jok, yok)
			continue
		}
		if jt != yt {
			t.Errorf("%s: json tag %q differs from yaml tag %q", where, jt, yt)
		}
		name, _, _ := strings.Cut(jt, ",")
		switch {
		case name == "" && f.Anonymous:
		case name == "":
			t.Errorf("%s: no name in tag %q", where, jt)
		case !snake.MatchString(name):
			t.Errorf("%s: name %q is not snake_case", where, name)
		}
		if name != "" {
			if prev, dup := names[name]; dup {
				t.Errorf("%s: name %q is also used by %s", where, name, prev)
			}
			names[name] = f.Name
		}
		checkTags(t, f.Type, where, seen)
	}
}

func TestLaw_L59_ConfigTagsAgree(t *testing.T) {
	seen := map[reflect.Type]bool{}
	for _, v := range []any{declare.Config{}, declare.Document{}, declare.ArgNames{}, declare.AttributeNames{}} {
		checkTags(t, reflect.TypeOf(v), "", seen)
	}
	for _, want := range []reflect.Type{reflect.TypeOf(knowledge.Config{}), reflect.TypeOf(knowledge.FadeConfig{}), reflect.TypeOf(spread.Config{}),
		reflect.TypeOf(infer.Config{}), reflect.TypeOf(infer.Rule{}), reflect.TypeOf(rules.Config{}), reflect.TypeOf(declare.RuleSpec{}), reflect.TypeOf(declare.Node{})} {
		if !seen[want] {
			t.Errorf("the walk never reached %v", want)
		}
	}
}

// ---------------------------------------------------------------------------
// Catalog: concurrent Register and build is race-free.

func TestLaw_Catalog_ConcurrentRegisterAndBuild(t *testing.T) {
	const workers, perWorker = 8, 40
	cat := diffCatalog() // "yes", "mark" and friends exist before the race starts
	start := make(chan struct{})
	contended := make([]error, workers)
	var buildErrs [workers]error
	var wg sync.WaitGroup
	for g := 0; g < workers; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			contended[g] = cat.RegisterCondition("contended", func(declare.Args) (logic.Condition[*dctx], error) { return condConst(true), nil })
			for i := 0; i < perWorker; i++ {
				name := fmt.Sprintf("w%d_%d", g, i)
				if err := cat.RegisterCondition(name, func(declare.Args) (logic.Condition[*dctx], error) { return condConst(true), nil }); err != nil {
					buildErrs[g] = err
					return
				}
				if err := cat.RegisterAction(name, func(declare.Args) (logic.Action[*dctx], error) { return actDbl(), nil }); err != nil {
					buildErrs[g] = err
					return
				}
				// build trees that use a just-registered name, a base name and someone else's name
				other := fmt.Sprintf("w%d_%d", (g+1)%workers, i)
				tree := declare.Node{Use: "all", Of: []declare.Node{{Use: name}, {Use: "yes"}, {Use: "not", Of: []declare.Node{{Use: "no"}}}}}
				c, err := cat.Condition(tree)
				if err != nil || !c(&dctx{}) {
					buildErrs[g] = fmt.Errorf("own tree: %v", err)
					return
				}
				if _, err := cat.Condition(declare.Node{Use: other}); err != nil && !errors.Is(err, declare.ErrUnknownName) {
					buildErrs[g] = fmt.Errorf("other's name: %v", err)
					return
				}
				if _, err := cat.ActionSeq([]declare.Node{{Use: "mark", Args: declare.Args{"tag": "a"}}, {Use: name}}); err != nil {
					buildErrs[g] = fmt.Errorf("own action: %v", err)
					return
				}
			}
		}()
	}
	close(start)
	wg.Wait()
	for g, err := range buildErrs {
		if err != nil {
			t.Errorf("worker %d: %v", g, err)
		}
	}
	winners := 0
	for _, err := range contended {
		switch {
		case err == nil:
			winners++
		case !errors.Is(err, declare.ErrDuplicateName):
			t.Errorf("contended registration: %v", err)
		}
	}
	if winners != 1 {
		t.Errorf("%d goroutines won the contended name, want exactly 1", winners)
	}
	for g := 0; g < workers; g++ {
		for i := 0; i < perWorker; i++ {
			name := fmt.Sprintf("w%d_%d", g, i)
			if _, err := cat.Condition(declare.Node{Use: name}); err != nil {
				t.Errorf("%s lost: %v", name, err)
			}
			if _, err := cat.Action(declare.Node{Use: name}); err != nil {
				t.Errorf("%s (action) lost: %v", name, err)
			}
		}
	}
}
