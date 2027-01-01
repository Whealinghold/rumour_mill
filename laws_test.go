package rumourmill

// Repo-wide laws: rules of the architecture that hold for every package, so
// they are checked on the source and on the public constructors rather than on
// one package's behaviour.

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/Whealinghold/rumour_mill/declare"
	"github.com/Whealinghold/rumour_mill/infer"
	"github.com/Whealinghold/rumour_mill/knowledge"
	"github.com/Whealinghold/rumour_mill/rules"
	"github.com/Whealinghold/rumour_mill/spread"
)

// lawSourceFiles parses every non-test Go file of the repository, adapters
// included, and calls f with it. It skips .git, doc, testdata and internal
// (test support).
func lawSourceFiles(t *testing.T, f func(path string, fset *token.FileSet, file *ast.File)) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "doc", "testdata", "internal", "graphify-out":
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, nil, parser.ParseComments)
		if err != nil {
			return err
		}
		n++
		f(filepath.ToSlash(path), fset, file)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// ---- L60: no init, no mutable package-level state -------------------------------

// lawGlobalVars lists the package-level state a file declares: every init
// function and every package-level variable except blank compile-time
// assertions and sentinel errors (Err... = errors.New or fmt.Errorf).
func lawGlobalVars(file *ast.File) (problems, sentinels []string) {
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Recv == nil && d.Name.Name == "init" {
				problems = append(problems, "func init")
			}
		case *ast.GenDecl:
			if d.Tok != token.VAR {
				continue
			}
			for _, spec := range d.Specs {
				vs := spec.(*ast.ValueSpec)
				for i, name := range vs.Names {
					if name.Name == "_" {
						continue
					}
					if i < len(vs.Values) && lawIsSentinel(name.Name, vs.Values[i]) {
						sentinels = append(sentinels, name.Name)
						continue
					}
					problems = append(problems, name.Name)
				}
			}
		}
	}
	return problems, sentinels
}

func lawIsSentinel(name string, value ast.Expr) bool {
	if !strings.HasPrefix(name, "Err") && !strings.HasPrefix(name, "err") {
		return false
	}
	call, ok := value.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && ((pkg.Name == "errors" && sel.Sel.Name == "New") || (pkg.Name == "fmt" && sel.Sel.Name == "Errorf"))
}

// L60: architecture rule 5. The library has no init(), no registries and no
// mutable package-level variables. Sentinel errors are the one convention
// allowed; a lookup table may stay only if it is listed here with a reason.
func TestLaw_L60_NoInitAndNoMutablePackageState(t *testing.T) {
	// allowed lists package-level variables that are read-only tables by
	// convention. A map or slice is mutable by construction, so each entry
	// is a debt: convert it to a switch or a function returning a fresh value
	// and delete the entry. The law fails if an entry goes stale.
	allowed := map[string]string{}
	used := map[string]bool{}
	sentinelCount := 0
	scanned := lawSourceFiles(t, func(path string, _ *token.FileSet, file *ast.File) {
		problems, sentinels := lawGlobalVars(file)
		sentinelCount += len(sentinels)
		for _, p := range problems {
			key := file.Name.Name + "." + p
			if _, ok := allowed[key]; ok {
				used[key] = true
				continue
			}
			t.Errorf("%s: package-level %s; architecture rule 5 allows no init() and no mutable package state", path, p)
		}
	})
	for key := range allowed {
		if !used[key] {
			t.Errorf("allowed entry %s is stale: the variable is gone, so delete the entry", key)
		}
	}
	if scanned < 15 || sentinelCount < 5 {
		t.Fatalf("the scan saw %d files and %d sentinel errors; it is not guarding anything", scanned, sentinelCount)
	}
}

// The scanner must see what it claims to forbid.
func TestLaw_L60_ScannerDetectsViolations(t *testing.T) {
	src := `package p
import ("errors"; "fmt")
var ErrA = errors.New("a")
var errB = fmt.Errorf("b")
var _ fmt.Stringer = (*T)(nil)
var cache = map[string]int{}
var ErrNotASentinel = make(chan int)
var a, b = 1, 2
type T struct{}
func (T) String() string { return "" }
func init() { cache["x"] = 1 }
func (T) init() {}
`
	file, err := parser.ParseFile(token.NewFileSet(), "p.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	problems, sentinels := lawGlobalVars(file)
	want := []string{"cache", "ErrNotASentinel", "a", "b", "func init"}
	got := map[string]bool{}
	for _, p := range problems {
		got[p] = true
	}
	for _, w := range want {
		if !got[w] {
			t.Errorf("scanner missed %q; found %v", w, problems)
		}
	}
	if len(problems) != len(want) || len(sentinels) != 2 {
		t.Errorf("problems = %v, sentinels = %v", problems, sentinels)
	}
}

// ---- L61: concurrency is documented; defaults are fresh ---------------------------

// lawExemptKinds are the reasons a type may omit a concurrency statement.
// Each reason names the shape the type must have, so a state-holding type
// cannot be exempted by mistake.
const (
	lawPlainData   = "plain data: no unexported fields, nothing shared"
	lawFuncType    = "function type: concurrency is that of the function the caller supplies"
	lawEnum        = "named scalar value"
	lawConsumerAPI = "consumer-side interface: concurrency is the implementation's"
	lawPerCall     = "per-call value owned by one Spread call"
)

func lawShapeOK(reason string, ts *ast.TypeSpec) bool {
	switch reason {
	case lawPlainData:
		switch ty := ts.Type.(type) {
		case *ast.StructType:
			for _, f := range ty.Fields.List {
				for _, n := range f.Names {
					if !n.IsExported() {
						return false
					}
				}
			}
			return true
		case *ast.MapType:
			return true
		}
	case lawFuncType:
		_, ok := ts.Type.(*ast.FuncType)
		return ok
	case lawEnum:
		_, ok := ts.Type.(*ast.Ident)
		return ok
	case lawConsumerAPI:
		_, ok := ts.Type.(*ast.InterfaceType)
		return ok
	case lawPerCall:
		_, ok := ts.Type.(*ast.StructType)
		return ok
	}
	return false
}

// lawStateful are the types that hold state; their docs must state the
// guarantee, and must say "safe" or "not safe".
var lawStatefulTypes = []string{"knowledge.Store", "spread.Spreader", "infer.Engine", "rules.Registry", "declare.Catalog", "rumourprom.Metrics", "rumourotel.Metrics"}

func lawTypeDocs(t *testing.T) (docs map[string]string, specs map[string]*ast.TypeSpec) {
	t.Helper()
	docs, specs = map[string]string{}, map[string]*ast.TypeSpec{}
	lawSourceFiles(t, func(_ string, _ *token.FileSet, file *ast.File) {
		for _, decl := range file.Decls {
			g, ok := decl.(*ast.GenDecl)
			if !ok || g.Tok != token.TYPE {
				continue
			}
			for _, spec := range g.Specs {
				ts := spec.(*ast.TypeSpec)
				if !ts.Name.IsExported() {
					continue
				}
				doc := ts.Doc
				if doc == nil && len(g.Specs) == 1 {
					doc = g.Doc
				}
				key := file.Name.Name + "." + ts.Name.Name
				specs[key] = ts
				if doc != nil {
					docs[key] = strings.ToLower(doc.Text())
				}
			}
		}
	})
	return docs, specs
}

// L61: architecture rule 10. Every exported type either states its concurrency
// guarantee in its doc comment (the word "concurrent" or "concurrency") or is
// on the exempt list below with the reason it needs none.
func TestLaw_L61_ExportedTypesStateTheirConcurrencyGuarantee(t *testing.T) {
	exempt := map[string]string{}
	for reason, names := range map[string][]string{
		lawPlainData: {
			"knowledge.AddResult", "knowledge.Config", "knowledge.Fact", "knowledge.Hooks", "knowledge.Provenance", "knowledge.PruneResult", "knowledge.Query",
			"rules.Config", "rules.Fired", "rules.Layer", "rules.LayerStats", "rules.RegisterEvent", "rules.Result", "rules.Rule", "rules.UnregisterEvent",
			"spread.Config", "spread.Dropped", "spread.Result", "spread.SkippedListeners", "spread.Transfer", "spread.TypedEncounter", "spread.Withheld",
			"infer.Config", "infer.Product", "infer.Requirement", "infer.Result", "infer.Rule",
			"declare.ArgNames", "declare.Args", "declare.AttributeNames", "declare.Attributes", "declare.Bindings", "declare.Config",
			"declare.Document", "declare.Node", "declare.RulesConfig", "declare.RuleSpec", "declare.SpreadingSpec",
		},
		lawFuncType: {
			"knowledge.Fader", "knowledge.MergePolicy", "knowledge.Option", "logic.Action", "logic.Condition",
			"spread.Option", "spread.TypedOption", "infer.Option", "declare.Decoder", "rumourotel.Option",
		},
		lawEnum:        {"knowledge.Decision", "knowledge.Outcome", "knowledge.Tick", "rules.StopMode"},
		lawConsumerAPI: {"spread.Holder", "rumourprom.RuleRegistry", "rumourotel.RuleRegistry"},
		lawPerCall:     {"spread.Encounter"},
	} {
		for _, n := range names {
			exempt[n] = reason
		}
	}
	docs, specs := lawTypeDocs(t)
	for name, reason := range exempt {
		ts, ok := specs[name]
		switch {
		case !ok:
			t.Errorf("exempt entry %s no longer exists; delete it", name)
		case !lawShapeOK(reason, ts):
			t.Errorf("%s is exempt as %q but has a different shape; a type with state must document its concurrency", name, reason)
		}
	}
	required := 0
	for name := range specs {
		if _, ok := exempt[name]; ok {
			continue
		}
		required++
		if d, ok := docs[name]; !ok {
			t.Errorf("%s has no doc comment", name)
		} else if !strings.Contains(d, "concurren") {
			t.Errorf("%s: the doc comment does not state its concurrency guarantee (the word concurrent or concurrency); document it, or list the type as exempt if it is plain data", name)
		}
	}
	for _, name := range lawStatefulTypes {
		if _, ok := specs[name]; !ok {
			t.Errorf("%s not found; the stateful type list is stale", name)
			continue
		}
		if _, ok := exempt[name]; ok {
			t.Errorf("%s holds state and cannot be exempt", name)
		}
		if d := docs[name]; !strings.Contains(d, "safe") {
			t.Errorf("%s: its doc must say whether it is safe for concurrent use", name)
		}
	}
	if required < len(lawStatefulTypes) {
		t.Errorf("only %d types are held to the law; the scan is not guarding anything", required)
	}
}

// lawMutateDeep changes every map, slice and pointee reachable from v through
// exported fields, and reports how many containers it changed.
func lawMutateDeep(v reflect.Value) int {
	n := 0
	switch v.Kind() {
	case reflect.Pointer:
		if !v.IsNil() {
			n += lawMutateDeep(v.Elem())
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				n += lawMutateDeep(v.Field(i))
			}
		}
	case reflect.Map:
		if v.IsNil() {
			return 0
		}
		for _, k := range v.MapKeys() {
			v.SetMapIndex(k, reflect.Zero(v.Type().Elem()))
		}
		key := reflect.New(v.Type().Key()).Elem()
		if key.Kind() == reflect.String {
			key.SetString("mutated-by-a-law")
		}
		v.SetMapIndex(key, reflect.New(v.Type().Elem()).Elem())
		n++
	case reflect.Slice:
		if v.IsNil() {
			return 0
		}
		for i := 0; i < v.Len(); i++ {
			v.Index(i).Set(reflect.Zero(v.Type().Elem()))
		}
		if v.Len() > 0 {
			n++
		}
	}
	return n
}

// L61 (defaults): a Default...() constructor returns a value nobody else holds.
// Mutating every map and slice of one result leaves the next call untouched.
func TestLaw_L61_DefaultConfigsAreFreshCopies(t *testing.T) {
	for name, tc := range map[string]struct {
		make      func() any
		minChange int // containers the mutation must reach, so the law cannot pass vacuously
	}{
		"knowledge.DefaultConfig":       {func() any { return knowledge.DefaultConfig() }, 1},
		"spread.DefaultConfig":          {func() any { return spread.DefaultConfig() }, 0},
		"infer.DefaultConfig":           {func() any { return infer.DefaultConfig() }, 0},
		"rules.DefaultConfig":           {func() any { return rules.DefaultConfig() }, 0},
		"declare.DefaultConfig":         {func() any { return declare.DefaultConfig() }, 1},
		"declare.DefaultRulesConfig":    {func() any { return declare.DefaultRulesConfig() }, 0},
		"declare.DefaultAttributeNames": {func() any { return declare.DefaultAttributeNames() }, 0},
		"declare.DefaultArgNames":       {func() any { return declare.DefaultArgNames() }, 0},
	} {
		t.Run(name, func(t *testing.T) {
			if a, b := tc.make(), tc.make(); !reflect.DeepEqual(a, b) {
				t.Fatalf("two calls differ:\n%+v\n%+v", a, b)
			}
			want := tc.make()
			dirty := tc.make()
			ptr := reflect.New(reflect.TypeOf(dirty))
			ptr.Elem().Set(reflect.ValueOf(dirty))
			changed := lawMutateDeep(ptr)
			if changed < tc.minChange {
				t.Fatalf("the mutation reached %d containers, want at least %d", changed, tc.minChange)
			}
			if tc.minChange > 0 && reflect.DeepEqual(ptr.Elem().Interface(), want) {
				t.Fatal("the mutation changed nothing, so the law proves nothing")
			}
			if got := tc.make(); !reflect.DeepEqual(got, want) {
				t.Errorf("mutating one result changed the next call:\n got  %+v\n want %+v", got, want)
			}
		})
	}
}
