// Command logclash finds structured log keys that a Go program logs with
// different JSON types, such as "status" as a number in one place and a
// string in another, or "user" as a string in one place and an object in
// another. Log stores that fix a field's type from the first value they see
// (Elasticsearch, OpenSearch and others) reject or drop the lines that
// disagree.
//
// It reads Go source with go/types, through `go list -export`, and supports
// log/slog, go.uber.org/zap and github.com/sirupsen/logrus, including wrapper functions that pass their
// variadic arguments on to them. It uses only the standard library.
//
// Packages that don't build, patterns that match nothing, and code with no
// log calls it understands are refused with exit code 2.
package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

const version = "0.1.0"

const maxShown = 3 // occurrences shown per type in a finding

// Kind is the JSON type a value ends up as in a log line.
type Kind int

const (
	kUnknown Kind = iota
	kString
	kNumber
	kBool
	kObject
)

func (k Kind) String() string {
	switch k {
	case kString:
		return "string"
	case kNumber:
		return "number"
	case kBool:
		return "bool"
	case kObject:
		return "object"
	}
	return "unknown"
}

// occurrence is one place where a key is logged.
type occurrence struct {
	path   string // dotted key path, groups and namespaces included
	kind   Kind
	pos    token.Position
	lib    string // "slog", "zap" or "logrus"
	text   string // short source text
	note   string // extra detail, such as a zap encoder assumption
	parent string // set when this occurrence only makes path an object: the child path
}

// unchecked is a place that could not be checked statically.
type unchecked struct {
	pos    token.Position
	reason string
}

// callSpec says how to read the arguments of a supported call.
type callSpec struct {
	form  int // formSlogKV, formSlogAttrs, formZapFields, formSugarKV
	start int // index of the first key, attribute or field argument
	lib   string
	via   string // wrapper function name, if any
}

const (
	formSlogKV = iota + 1
	formSlogAttrs
	formZapFields
	formSugarKV
	formLogrusField
	formLogrusFields
	formLogrusError
)

const (
	slogPkg   = "log/slog"
	zapPkg    = "go.uber.org/zap"
	logrusPkg = "github.com/sirupsen/logrus"
)

// builtinSpecs lists the log calls logclash understands, by types.Func.FullName.
var builtinSpecs = map[string]callSpec{}

func init() {
	for _, lvl := range []string{"Debug", "Info", "Warn", "Error"} {
		builtinSpecs[slogPkg+"."+lvl] = callSpec{form: formSlogKV, start: 1, lib: "slog"}
		builtinSpecs[slogPkg+"."+lvl+"Context"] = callSpec{form: formSlogKV, start: 2, lib: "slog"}
		builtinSpecs["(*"+slogPkg+".Logger)."+lvl] = callSpec{form: formSlogKV, start: 1, lib: "slog"}
		builtinSpecs["(*"+slogPkg+".Logger)."+lvl+"Context"] = callSpec{form: formSlogKV, start: 2, lib: "slog"}
	}
	builtinSpecs[slogPkg+".Log"] = callSpec{form: formSlogKV, start: 3, lib: "slog"}
	builtinSpecs[slogPkg+".LogAttrs"] = callSpec{form: formSlogAttrs, start: 3, lib: "slog"}
	builtinSpecs["(*"+slogPkg+".Logger).Log"] = callSpec{form: formSlogKV, start: 3, lib: "slog"}
	builtinSpecs["(*"+slogPkg+".Logger).LogAttrs"] = callSpec{form: formSlogAttrs, start: 3, lib: "slog"}
	builtinSpecs["(*"+slogPkg+".Logger).With"] = callSpec{form: formSlogKV, start: 0, lib: "slog"}
	builtinSpecs["(*"+slogPkg+".Record).Add"] = callSpec{form: formSlogKV, start: 0, lib: "slog"}
	builtinSpecs["(*"+slogPkg+".Record).AddAttrs"] = callSpec{form: formSlogAttrs, start: 0, lib: "slog"}

	for _, lvl := range []string{"Debug", "Info", "Warn", "Error", "DPanic", "Panic", "Fatal"} {
		builtinSpecs["(*"+zapPkg+".Logger)."+lvl] = callSpec{form: formZapFields, start: 1, lib: "zap"}
		builtinSpecs["(*"+zapPkg+".SugaredLogger)."+lvl+"w"] = callSpec{form: formSugarKV, start: 1, lib: "zap"}
	}
	builtinSpecs["(*"+zapPkg+".Logger).Log"] = callSpec{form: formZapFields, start: 2, lib: "zap"}
	builtinSpecs["(*"+zapPkg+".Logger).With"] = callSpec{form: formZapFields, start: 0, lib: "zap"}
	builtinSpecs["(*"+zapPkg+".SugaredLogger).Logw"] = callSpec{form: formSugarKV, start: 2, lib: "zap"}
	builtinSpecs["(*"+zapPkg+".SugaredLogger).With"] = callSpec{form: formSugarKV, start: 0, lib: "zap"}

	for _, recv := range []string{
		logrusPkg + ".",
		"(*" + logrusPkg + ".Logger).",
		"(*" + logrusPkg + ".Entry).",
		"(" + logrusPkg + ".FieldLogger).",
		"(" + logrusPkg + ".Ext1FieldLogger).",
	} {
		builtinSpecs[recv+"WithField"] = callSpec{form: formLogrusField, start: 0, lib: "logrus"}
		builtinSpecs[recv+"WithFields"] = callSpec{form: formLogrusFields, start: 0, lib: "logrus"}
		builtinSpecs[recv+"WithError"] = callSpec{form: formLogrusError, start: 0, lib: "logrus"}
	}
}

// Keys the default handlers and encoders write themselves.
var builtinKeys = map[string]map[string]bool{
	"slog":   {"time": true, "level": true, "msg": true, "source": true},
	"zap":    {"ts": true, "level": true, "msg": true, "caller": true, "stacktrace": true, "logger": true},
	"logrus": {"time": true, "level": true, "msg": true, "func": true, "file": true},
}

type refusal struct{ msg string }

func (r refusal) Error() string { return r.msg }

func refuse(format string, args ...any) error { return refusal{fmt.Sprintf(format, args...)} }

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("logclash", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("C", "", "run in `dir`, the directory of the Go module to check")
	tags := fs.String("tags", "", "comma-separated build `tags`, passed to go list")
	fail := fs.Bool("fail", false, "exit 1 when there are findings")
	verbose := fs.Bool("v", false, "list every place that could not be checked")
	asJSON := fs.Bool("json", false, "print the result as JSON")
	showVersion := fs.Bool("version", false, "print the version and exit")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: logclash [-fail] [-v] [-json] [-C dir] [-tags tags] [packages]")
		fmt.Fprintln(stderr, "Finds log keys logged with different JSON types (log/slog, go.uber.org/zap and logrus).")
		fmt.Fprintln(stderr, "packages defaults to ./... . Exit codes: 0 done, 1 findings with -fail, 2 nothing could be checked.")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Fprintln(stdout, "logclash", version)
		return 0
	}
	patterns := fs.Args()
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}
	label := strings.Join(patterns, " ")
	if *dir != "" {
		label = *dir + ": " + label
	}
	res, err := analyze(*dir, *tags, patterns)
	if err != nil {
		fmt.Fprintf(stderr, "logclash: nothing was checked: %s: %v\n", label, err)
		return 2
	}
	if countTyped(res.occs) == 0 {
		fmt.Fprintf(stderr, "logclash: nothing was checked: %s: found %d log call(s), but no key with a constant name and a value of known type, so there was nothing to compare (-v lists why)\n", label, totalCalls(res.calls))
		if *verbose {
			for _, u := range res.unchecked {
				fmt.Fprintf(stderr, "  %s  %s\n", res.rel(u.pos), u.reason)
			}
		}
		return 2
	}
	findings := findClashes(res.occs)
	if *asJSON {
		if err := reportJSON(stdout, res, findings); err != nil {
			fmt.Fprintf(stderr, "logclash: %v\n", err)
			return 2
		}
	} else {
		report(stdout, label, res, findings, *verbose)
	}
	if *fail && len(findings) > 0 {
		return 1
	}
	return 0
}

// result is what analysis collected.
type result struct {
	packages  int
	calls     map[string]int // per library
	occs      []occurrence
	unchecked []unchecked
	wrappers  []string
	base      string // directory positions are shown relative to
}

// listedPackage holds the go list fields logclash reads.
type listedPackage struct {
	ImportPath      string
	Name            string
	Dir             string
	Export          string
	CompiledGoFiles []string
	GoFiles         []string
	DepOnly         bool
	Standard        bool
	ImportMap       map[string]string
	Incomplete      bool
	Error           *struct{ Err string }
	DepsErrors      []*struct{ Err string }
}

func goCommand() string {
	if root := runtime.GOROOT(); root != "" {
		name := "go"
		if runtime.GOOS == "windows" {
			name = "go.exe"
		}
		p := filepath.Join(root, "bin", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "go"
}

func analyze(dir, tags string, patterns []string) (*result, error) {
	if dir != "" {
		st, err := os.Stat(dir)
		if err != nil {
			return nil, refuse("%v", err)
		}
		if !st.IsDir() {
			return nil, refuse("%s is not a directory; -C takes the directory of a Go module", dir)
		}
	}
	args := []string{"list", "-e", "-export", "-deps", "-json=ImportPath,Name,Dir,Export,CompiledGoFiles,GoFiles,DepOnly,Standard,ImportMap,Incomplete,Error,DepsErrors"}
	if tags != "" {
		args = append(args, "-tags", tags)
	}
	args = append(args, "--")
	args = append(args, patterns...)
	cmd := exec.Command(goCommand(), args...)
	cmd.Dir = dir
	// Use the Go toolchain this program was built with, so the export data
	// matches the importer compiled into it.
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local")
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	runErr := cmd.Run()
	if runErr != nil {
		msg := firstLines(errOut.String(), 6)
		if msg == "" {
			msg = runErr.Error()
		}
		return nil, refuse("go list failed, so the packages don't load or build:\n%s", msg)
	}
	var pkgs []*listedPackage
	dec := json.NewDecoder(&out)
	for {
		var p listedPackage
		if err := dec.Decode(&p); err == io.EOF {
			break
		} else if err != nil {
			return nil, refuse("can't read go list output: %v", err)
		}
		pkgs = append(pkgs, &p)
	}
	exports := map[string]string{}
	var targets []*listedPackage
	for _, p := range pkgs {
		if p.Error != nil {
			return nil, refuse("go list can't load or build %s: %s", p.ImportPath, strings.TrimSpace(p.Error.Err))
		}
		if len(p.DepsErrors) > 0 && p.DepsErrors[0] != nil {
			return nil, refuse("a dependency of %s doesn't build: %s", p.ImportPath, strings.TrimSpace(p.DepsErrors[0].Err))
		}
		if p.Incomplete {
			return nil, refuse("package %s is incomplete (a dependency failed to load)", p.ImportPath)
		}
		if p.Export != "" {
			exports[p.ImportPath] = p.Export
		}
		if !p.DepOnly {
			targets = append(targets, p)
		}
	}
	if len(targets) == 0 {
		return nil, refuse("the patterns match no packages")
	}
	if msg := firstLines(errOut.String(), 6); strings.Contains(msg, "matched no packages") {
		return nil, refuse("%s", msg)
	}

	base := dir
	if base == "" {
		base, _ = os.Getwd()
	}
	if abs, err := filepath.Abs(base); err == nil {
		base = abs
	}
	fset := token.NewFileSet()
	lookup := func(path string) (io.ReadCloser, error) {
		f, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", path)
		}
		return os.Open(f)
	}
	imp := importer.ForCompiler(fset, "gc", lookup)

	a := &analyzer{
		fset:     fset,
		specs:    map[string]callSpec{},
		calls:    map[string]int{},
		varExprs: map[*types.Var][]ast.Expr{},
	}
	for k, v := range builtinSpecs {
		a.specs[k] = v
	}
	var checked []*checkedPackage
	for _, p := range targets {
		files := p.CompiledGoFiles
		if len(files) == 0 {
			files = p.GoFiles
		}
		if len(files) == 0 {
			continue
		}
		cp, err := a.check(p, files, imp)
		if err != nil {
			return nil, err
		}
		checked = append(checked, cp)
	}
	if len(checked) == 0 {
		return nil, refuse("the packages have no Go files to check")
	}
	a.findWrappers(checked)
	for _, cp := range checked {
		a.collectVars(cp)
	}
	for _, cp := range checked {
		a.walk(cp)
	}
	if totalCalls(a.calls) == 0 {
		return nil, refuse("found no log/slog, go.uber.org/zap or logrus log calls in %d package(s), so there was nothing to compare", len(checked))
	}
	sort.Strings(a.wrappers)
	return &result{
		packages:  len(checked),
		calls:     a.calls,
		occs:      a.occs,
		unchecked: a.unchecked,
		wrappers:  a.wrappers,
		base:      base,
	}, nil
}

func totalCalls(calls map[string]int) int {
	n := 0
	for _, c := range calls {
		n += c
	}
	return n
}

func plural(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

func firstLines(s string, n int) string {
	s = strings.TrimSpace(s)
	lines := strings.Split(s, "\n")
	if len(lines) > n {
		lines = append(lines[:n], fmt.Sprintf("(and %d more lines)", len(lines)-n))
	}
	return strings.Join(lines, "\n")
}

type checkedPackage struct {
	path  string
	files []*ast.File
	info  *types.Info
	pkg   *types.Package
}

type analyzer struct {
	fset      *token.FileSet
	specs     map[string]callSpec
	calls     map[string]int
	occs      []occurrence
	unchecked []unchecked
	wrappers  []string
	varExprs  map[*types.Var][]ast.Expr // assignments to logger variables
	cur       *checkedPackage
}

type mappedImporter struct {
	imp types.ImporterFrom
	m   map[string]string
}

func (m mappedImporter) Import(path string) (*types.Package, error) {
	return m.ImportFrom(path, "", 0)
}

func (m mappedImporter) ImportFrom(path, dir string, mode types.ImportMode) (*types.Package, error) {
	if p, ok := m.m[path]; ok {
		path = p
	}
	return m.imp.ImportFrom(path, dir, mode)
}

func (a *analyzer) check(p *listedPackage, names []string, imp types.Importer) (*checkedPackage, error) {
	var files []*ast.File
	for _, name := range names {
		if !filepath.IsAbs(name) {
			name = filepath.Join(p.Dir, name)
		}
		f, err := parser.ParseFile(a.fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			return nil, refuse("can't parse %s: %v", name, err)
		}
		files = append(files, f)
	}
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Uses:       map[*ast.Ident]types.Object{},
		Defs:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	var firstErr error
	conf := types.Config{
		Importer: mappedImporter{imp: imp.(types.ImporterFrom), m: p.ImportMap},
		Error: func(err error) {
			if firstErr == nil {
				firstErr = err
			}
		},
	}
	pkg, _ := conf.Check(p.ImportPath, a.fset, files, info)
	if firstErr != nil {
		return nil, refuse("type-checking %s failed: %v (if the go command and the Go that built logclash differ, run logclash with the same Go version)", p.ImportPath, firstErr)
	}
	return &checkedPackage{path: p.ImportPath, files: files, info: info, pkg: pkg}, nil
}

// calleeFunc returns the function or method a call calls, if it is static.
func calleeFunc(info *types.Info, call *ast.CallExpr) *types.Func {
	fun := ast.Unparen(call.Fun)
	if ix, ok := fun.(*ast.IndexExpr); ok {
		fun = ix.X
	} else if ix, ok := fun.(*ast.IndexListExpr); ok {
		fun = ix.X
	}
	var id *ast.Ident
	switch f := fun.(type) {
	case *ast.Ident:
		id = f
	case *ast.SelectorExpr:
		id = f.Sel
	default:
		return nil
	}
	fn, _ := info.Uses[id].(*types.Func)
	if fn == nil {
		return nil
	}
	if o := fn.Origin(); o != nil {
		fn = o
	}
	return fn
}

func funcName(fn *types.Func) string { return fn.FullName() }

// findWrappers finds functions that pass their own variadic parameter on to
// a supported call, and adds them as supported calls. It repeats until no
// new wrapper appears, so wrappers of wrappers are found too.
func (a *analyzer) findWrappers(pkgs []*checkedPackage) {
	for changed := true; changed; {
		changed = false
		for _, cp := range pkgs {
			for _, f := range cp.files {
				for _, decl := range f.Decls {
					fd, ok := decl.(*ast.FuncDecl)
					if !ok || fd.Body == nil {
						continue
					}
					fn, _ := cp.info.Defs[fd.Name].(*types.Func)
					if fn == nil {
						continue
					}
					name := funcName(fn)
					if _, done := a.specs[name]; done {
						continue
					}
					sig := fn.Type().(*types.Signature)
					if !sig.Variadic() {
						continue
					}
					param := sig.Params().At(sig.Params().Len() - 1)
					var found *callSpec
					ast.Inspect(fd.Body, func(n ast.Node) bool {
						if found != nil {
							return false
						}
						if _, ok := n.(*ast.FuncLit); ok {
							return false
						}
						call, ok := n.(*ast.CallExpr)
						if !ok || !call.Ellipsis.IsValid() || len(call.Args) == 0 {
							return true
						}
						callee := calleeFunc(cp.info, call)
						if callee == nil {
							return true
						}
						spec, ok := a.specs[funcName(callee)]
						if !ok || len(call.Args)-1 < spec.start {
							return true
						}
						last, ok := ast.Unparen(call.Args[len(call.Args)-1]).(*ast.Ident)
						if !ok || cp.info.Uses[last] != param {
							return true
						}
						s := callSpec{form: spec.form, start: sig.Params().Len() - 1, lib: spec.lib, via: shortFuncName(fn)}
						found = &s
						return false
					})
					if found != nil {
						a.specs[name] = *found
						a.wrappers = append(a.wrappers, shortFuncName(fn)+" ("+found.lib+")")
						changed = true
					}
				}
			}
		}
	}
}

func shortFuncName(fn *types.Func) string {
	name := fn.Name()
	if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() != nil {
		t := sig.Recv().Type()
		ptr := ""
		if p, ok := t.(*types.Pointer); ok {
			t = p.Elem()
			ptr = "*"
		}
		if n, ok := types.Unalias(t).(*types.Named); ok {
			q := n.Obj().Name()
			if n.Obj().Pkg() != nil {
				q = n.Obj().Pkg().Name() + "." + q
			}
			return "(" + ptr + q + ")." + name
		}
	}
	if fn.Pkg() != nil {
		return fn.Pkg().Name() + "." + name
	}
	return name
}

// collectVars records what each local or package variable of a logger type
// is assigned, so group prefixes from WithGroup or zap.Namespace follow the
// variable.
func (a *analyzer) collectVars(cp *checkedPackage) {
	for _, f := range cp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.AssignStmt:
				if len(s.Lhs) != len(s.Rhs) {
					return true
				}
				for i, l := range s.Lhs {
					id, ok := ast.Unparen(l).(*ast.Ident)
					if !ok {
						continue
					}
					v, _ := cp.info.Defs[id].(*types.Var)
					if v == nil {
						v, _ = cp.info.Uses[id].(*types.Var)
					}
					if v != nil && isLoggerType(v.Type()) {
						a.varExprs[v] = append(a.varExprs[v], s.Rhs[i])
					}
				}
			case *ast.ValueSpec:
				if len(s.Names) != len(s.Values) {
					return true
				}
				for i, id := range s.Names {
					v, _ := cp.info.Defs[id].(*types.Var)
					if v != nil && isLoggerType(v.Type()) {
						a.varExprs[v] = append(a.varExprs[v], s.Values[i])
					}
				}
			}
			return true
		})
	}
}

func isNamed(t types.Type, pkg, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	if !ok || n.Obj().Pkg() == nil {
		return false
	}
	return n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

func isLoggerType(t types.Type) bool {
	if p, ok := types.Unalias(t).(*types.Pointer); ok {
		t = p.Elem()
	}
	return isNamed(t, slogPkg, "Logger") || isNamed(t, zapPkg, "Logger") || isNamed(t, zapPkg, "SugaredLogger")
}

// prefixOf returns the key prefix (group or namespace path) that a logger
// expression adds, and false if it can't be known.
func (a *analyzer) prefixOf(e ast.Expr, depth int) (string, bool) {
	if depth > 20 {
		return "", false
	}
	info := a.cur.info
	e = ast.Unparen(e)
	switch x := e.(type) {
	case *ast.CallExpr:
		fn := calleeFunc(info, x)
		if fn == nil {
			return "", true
		}
		sel, isSel := ast.Unparen(x.Fun).(*ast.SelectorExpr)
		name := funcName(fn)
		switch name {
		case "(*" + slogPkg + ".Logger).WithGroup":
			if !isSel || len(x.Args) != 1 {
				return "", false
			}
			p, ok := a.prefixOf(sel.X, depth+1)
			g, gok := constString(info, x.Args[0])
			if !ok || !gok {
				return "", false
			}
			if g == "" {
				return p, true
			}
			return join(p, g), true
		case "(*" + slogPkg + ".Logger).With",
			"(*" + zapPkg + ".Logger).Sugar", "(*" + zapPkg + ".SugaredLogger).Desugar",
			"(*" + zapPkg + ".Logger).Named", "(*" + zapPkg + ".SugaredLogger).Named",
			"(*" + zapPkg + ".Logger).WithOptions", "(*" + zapPkg + ".SugaredLogger).WithOptions":
			if !isSel {
				return "", true
			}
			return a.prefixOf(sel.X, depth+1)
		case "(*" + zapPkg + ".Logger).With", "(*" + zapPkg + ".SugaredLogger).With":
			if !isSel {
				return "", true
			}
			p, ok := a.prefixOf(sel.X, depth+1)
			if !ok {
				return "", false
			}
			for _, arg := range x.Args {
				if ns, isNS := zapNamespace(info, arg); isNS {
					if ns == "" {
						return "", false
					}
					p = join(p, ns)
				}
			}
			return p, true
		}
		return "", true
	case *ast.Ident:
		v, _ := info.Uses[x].(*types.Var)
		if v == nil || v.IsField() {
			return "", true
		}
		exprs := a.varExprs[v]
		if len(exprs) == 0 {
			return "", true
		}
		first := ""
		for i, ex := range exprs {
			if id, ok := ast.Unparen(ex).(*ast.Ident); ok && info.Uses[id] == v {
				continue
			}
			p, ok := a.prefixOf(ex, depth+1)
			if !ok {
				return "", false
			}
			if i == 0 {
				first = p
			} else if p != first {
				return "", false
			}
		}
		return first, true
	}
	return "", true
}

func join(prefix, key string) string {
	if prefix == "" {
		return key
	}
	return prefix + "." + key
}

func constString(info *types.Info, e ast.Expr) (string, bool) {
	tv, ok := info.Types[e]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

// zapNamespace reports whether e is a zap.Namespace(key) call.
func zapNamespace(info *types.Info, e ast.Expr) (string, bool) {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	if !ok {
		return "", false
	}
	fn := calleeFunc(info, call)
	if fn == nil || funcName(fn) != zapPkg+".Namespace" || len(call.Args) != 1 {
		return "", false
	}
	k, ok := constString(info, call.Args[0])
	if !ok {
		return "", true
	}
	return k, true
}

func (a *analyzer) walk(cp *checkedPackage) {
	a.cur = cp
	for _, f := range cp.files {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := calleeFunc(cp.info, call)
			if fn == nil {
				return true
			}
			spec, ok := a.specs[funcName(fn)]
			if !ok {
				return true
			}
			a.calls[spec.lib]++
			prefix := ""
			if sel, isSel := ast.Unparen(call.Fun).(*ast.SelectorExpr); isSel {
				if _, isMethod := cp.info.Selections[sel]; isMethod {
					p, ok := a.prefixOf(sel.X, 0)
					if !ok {
						a.skip(call.Pos(), "the logger's group or namespace prefix can't be worked out")
						return true
					}
					prefix = p
				}
			}
			args := call.Args
			if spec.start > len(args) {
				return true
			}
			args = args[spec.start:]
			if call.Ellipsis.IsValid() && len(args) > 0 {
				last := ast.Unparen(args[len(args)-1])
				args = args[:len(args)-1]
				if lit, ok := last.(*ast.CompositeLit); ok {
					args = append(append([]ast.Expr{}, args...), lit.Elts...)
				} else if !a.isForwardedParam(last) {
					a.skip(last.Pos(), "arguments passed on with ... from a slice")
				}
			}
			via := spec.lib
			if spec.via != "" {
				via = spec.via
			}
			switch spec.form {
			case formSlogKV:
				a.slogKV(args, prefix, via)
			case formSlogAttrs:
				for _, arg := range args {
					a.slogAttr(arg, prefix, via)
				}
			case formZapFields:
				a.zapFields(args, prefix, via)
			case formSugarKV:
				a.sugarKV(args, prefix, via)
			case formLogrusField:
				a.logrusField(args, prefix, via)
			case formLogrusFields:
				a.logrusFields(args, prefix, via)
			case formLogrusError:
				a.logrusError(args, prefix, via)
			}
			return true
		})
	}
}

// isForwardedParam reports whether e is a variadic parameter of a wrapper
// that logclash already treats as a supported call, so its contents are
// checked at the wrapper's call sites instead.
func (a *analyzer) isForwardedParam(e ast.Expr) bool {
	id, ok := e.(*ast.Ident)
	if !ok {
		return false
	}
	v, _ := a.cur.info.Uses[id].(*types.Var)
	if v == nil {
		return false
	}
	return a.isWrapperParam(v)
}

func (a *analyzer) isWrapperParam(v *types.Var) bool {
	for _, f := range a.cur.files {
		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Type.Params == nil || len(fd.Type.Params.List) == 0 {
				continue
			}
			last := fd.Type.Params.List[len(fd.Type.Params.List)-1]
			for _, n := range last.Names {
				if a.cur.info.Defs[n] == v {
					fn, _ := a.cur.info.Defs[fd.Name].(*types.Func)
					if fn == nil {
						return false
					}
					_, ok := a.specs[funcName(fn)]
					return ok
				}
			}
		}
	}
	return false
}

func (a *analyzer) pos(p token.Pos) token.Position { return a.fset.Position(p) }

func (a *analyzer) skip(p token.Pos, reason string) {
	a.unchecked = append(a.unchecked, unchecked{pos: a.pos(p), reason: reason})
}

func (a *analyzer) add(o occurrence) {
	a.occs = append(a.occs, o)
}

func (a *analyzer) typeOf(e ast.Expr) types.Type {
	tv, ok := a.cur.info.Types[e]
	if !ok {
		return nil
	}
	return tv.Type
}

func (a *analyzer) exprText(e ast.Expr) string {
	s := types.ExprString(e)
	if len(s) > 60 {
		s = s[:57] + "..."
	}
	return s
}

func (a *analyzer) typeText(t types.Type) string {
	return types.TypeString(t, func(p *types.Package) string {
		if p == a.cur.pkg {
			return ""
		}
		return p.Name()
	})
}

// slogKV reads alternating keys and values, and slog.Attr arguments, the
// way log/slog does.
func (a *analyzer) slogKV(args []ast.Expr, prefix, via string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		t := a.typeOf(arg)
		if t == nil {
			a.skip(arg.Pos(), "argument has no type information")
			return
		}
		if isNamed(t, slogPkg, "Attr") {
			a.slogAttr(arg, prefix, via)
			continue
		}
		if b, ok := types.Unalias(t).(*types.Basic); ok && (b.Kind() == types.String || b.Kind() == types.UntypedString) {
			key, isConst := constString(a.cur.info, arg)
			if i+1 >= len(args) {
				// A key with no value: log/slog logs it under !BADKEY, and go vet reports it.
				a.skip(arg.Pos(), "key with no value")
				return
			}
			val := args[i+1]
			i++
			if !isConst {
				a.skip(arg.Pos(), "key is not a constant string")
				continue
			}
			a.slogValue(arg.Pos(), join(prefix, key), key, prefix, val, via, fmt.Sprintf("%q, %s", key, a.exprText(val)))
			continue
		}
		if _, isIface := t.Underlying().(*types.Interface); isIface {
			a.skip(arg.Pos(), "argument of interface type in a key position; keys and values after it can't be paired")
			return
		}
		// Anything else in a key position is logged under !BADKEY; go vet reports it.
		a.skip(arg.Pos(), "argument in a key position is not a string or slog.Attr")
	}
}

func (a *analyzer) slogValue(pos token.Pos, path, key, prefix string, val ast.Expr, via, text string) {
	if prefix == "" && builtinKeys["slog"][key] {
		a.add(occurrence{path: path, kind: kUnknown, pos: a.pos(pos), lib: "slog", text: via + ": " + text, note: "builtin"})
	}
	// slog.Group nested in a key-value position is not valid; values of
	// type []slog.Attr become groups.
	t := a.typeOf(val)
	k, note := a.slogKindOf(val)
	if k == kUnknown {
		a.skip(val.Pos(), "value of type "+a.typeText(t)+" ("+note+")")
		return
	}
	a.add(occurrence{path: path, kind: k, pos: a.pos(pos), lib: "slog", text: via + ": " + text + " (" + a.typeText(t) + ")", note: note})
}

// slogKindOf returns the JSON kind log/slog's JSONHandler writes for v.
func (a *analyzer) slogKindOf(v ast.Expr) (Kind, string) {
	if call, ok := ast.Unparen(v).(*ast.CallExpr); ok {
		if fn := calleeFunc(a.cur.info, call); fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == slogPkg {
			switch fn.Name() {
			case "StringValue", "TimeValue":
				return kString, ""
			case "IntValue", "Int64Value", "Uint64Value", "Float64Value", "DurationValue":
				return kNumber, ""
			case "BoolValue":
				return kBool, ""
			case "GroupValue":
				if len(call.Args) > 0 {
					return kObject, ""
				}
				return kUnknown, "an empty group is left out"
			case "AnyValue":
				if len(call.Args) == 1 {
					return a.slogKindOf(call.Args[0])
				}
			}
		}
	}
	t := a.typeOf(v)
	if t == nil {
		return kUnknown, "no type information"
	}
	return slogKind(t)
}

func slogKind(t types.Type) (Kind, string) {
	t = types.Unalias(t)
	if b, ok := t.(*types.Basic); ok {
		return basicKind(b)
	}
	if isNamed(t, "time", "Duration") {
		return kNumber, ""
	}
	if isNamed(t, "time", "Time") {
		return kString, ""
	}
	if isNamed(t, slogPkg, "Value") {
		return kUnknown, "a slog.Value can hold any kind"
	}
	if s, ok := t.(*types.Slice); ok && isNamed(s.Elem(), slogPkg, "Attr") {
		return kObject, ""
	}
	if _, ok := t.Underlying().(*types.Interface); ok {
		if hasMethod(t, "Error") && !hasMethod(t, "MarshalJSON") && !hasMethod(t, "LogValue") {
			return kString, "error, logged as its message"
		}
		return kUnknown, "interface type, decided at run time"
	}
	if hasMethod(t, "LogValue") {
		return kUnknown, "LogValue method, resolved at run time"
	}
	if hasMethod(t, "MarshalJSON") {
		return kUnknown, "MarshalJSON method"
	}
	if hasMethod(t, "Error") {
		return kString, "error, logged as its message"
	}
	return jsonKind(t, false)
}

// jsonKind returns the kind encoding/json writes for a value of type t.
// elem is true for slice and array elements, which json encodes through a
// pointer when the methods need one.
func jsonKind(t types.Type, elem bool) (Kind, string) {
	t = types.Unalias(t)
	mt := t
	if elem {
		if _, isPtr := t.(*types.Pointer); !isPtr {
			mt = types.NewPointer(t)
		}
	}
	if _, ok := t.Underlying().(*types.Interface); ok {
		return kUnknown, "interface type, decided at run time"
	}
	if isNamed(t, "time", "Time") {
		return kString, ""
	}
	if p, ok := t.(*types.Pointer); ok && isNamed(p.Elem(), "time", "Time") {
		return kString, ""
	}
	if hasMethod(mt, "MarshalJSON") {
		return kUnknown, "MarshalJSON method"
	}
	if hasMethod(mt, "MarshalText") {
		return kString, "MarshalText method"
	}
	if isNamed(t, "encoding/json", "Number") {
		return kNumber, ""
	}
	switch u := t.Underlying().(type) {
	case *types.Basic:
		return basicKind(u)
	case *types.Struct:
		return kObject, ""
	case *types.Map:
		return kObject, ""
	case *types.Pointer:
		return jsonKind(u.Elem(), false)
	case *types.Slice:
		if b, ok := u.Elem().Underlying().(*types.Basic); ok && b.Kind() == types.Uint8 {
			pe := types.NewPointer(u.Elem())
			if !hasMethod(pe, "MarshalJSON") && !hasMethod(pe, "MarshalText") {
				return kString, "[]byte, base64"
			}
		}
		k, note := jsonKind(u.Elem(), true)
		return k, arrayNote(note)
	case *types.Array:
		k, note := jsonKind(u.Elem(), true)
		return k, arrayNote(note)
	}
	return kUnknown, "type encoding/json can't encode"
}

func arrayNote(note string) string {
	if note == "" {
		return "array"
	}
	return "array, " + note
}

func basicKind(b *types.Basic) (Kind, string) {
	info := b.Info()
	switch {
	case info&types.IsBoolean != 0:
		return kBool, ""
	case info&types.IsString != 0:
		return kString, ""
	case info&types.IsComplex != 0:
		return kUnknown, "complex number"
	case info&(types.IsInteger|types.IsFloat) != 0:
		if b.Kind() == types.UnsafePointer {
			return kUnknown, "unsafe.Pointer"
		}
		return kNumber, ""
	}
	return kUnknown, "untyped nil or unsafe value"
}

func hasMethod(t types.Type, name string) bool {
	ms := types.NewMethodSet(t)
	for i := 0; i < ms.Len(); i++ {
		f, ok := ms.At(i).Obj().(*types.Func)
		if !ok || f.Name() != name {
			continue
		}
		sig := f.Type().(*types.Signature)
		switch name {
		case "MarshalJSON", "MarshalText":
			return sig.Params().Len() == 0 && sig.Results().Len() == 2
		case "Error", "String":
			return sig.Params().Len() == 0 && sig.Results().Len() == 1 && isString(sig.Results().At(0).Type())
		case "LogValue":
			return sig.Params().Len() == 0 && sig.Results().Len() == 1 && isNamed(sig.Results().At(0).Type(), slogPkg, "Value")
		case "MarshalLogObject", "MarshalLogArray":
			return sig.Params().Len() == 1 && sig.Results().Len() == 1
		}
		return true
	}
	return false
}

func isString(t types.Type) bool {
	b, ok := types.Unalias(t).(*types.Basic)
	return ok && b.Kind() == types.String
}

// slogAttr reads one slog.Attr expression.
func (a *analyzer) slogAttr(e ast.Expr, prefix, via string) {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	var fn *types.Func
	if ok {
		fn = calleeFunc(a.cur.info, call)
	}
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != slogPkg || len(call.Args) < 1 {
		a.skip(e.Pos(), "slog.Attr built elsewhere")
		return
	}
	key, isConst := constString(a.cur.info, call.Args[0])
	if !isConst {
		a.skip(e.Pos(), "key is not a constant string")
		return
	}
	path := join(prefix, key)
	text := via + ": " + a.exprText(e)
	if prefix == "" && builtinKeys["slog"][key] && fn.Name() != "Group" {
		a.add(occurrence{path: path, kind: kUnknown, pos: a.pos(e.Pos()), lib: "slog", text: text, note: "builtin"})
	}
	var k Kind
	note := ""
	switch fn.Name() {
	case "String", "Time":
		k = kString
	case "Int", "Int64", "Uint64", "Float64", "Duration":
		k = kNumber
	case "Bool":
		k = kBool
	case "Any":
		if len(call.Args) != 2 {
			return
		}
		k, note = a.slogKindOf(call.Args[1])
		text += " (" + a.typeText(a.typeOf(call.Args[1])) + ")"
	case "Group":
		rest := call.Args[1:]
		if key == "" {
			// An empty key inlines the group's attributes.
			a.slogKV(rest, prefix, via)
			return
		}
		if len(rest) == 0 {
			return
		}
		if call.Ellipsis.IsValid() {
			a.skip(e.Pos(), "slog.Group with arguments passed on with ...")
			return
		}
		a.add(occurrence{path: path, kind: kObject, pos: a.pos(e.Pos()), lib: "slog", text: via + ": slog.Group(" + fmt.Sprintf("%q", key) + ", ...)"})
		a.slogKV(rest, path, via)
		return
	default:
		a.skip(e.Pos(), "slog."+fn.Name()+" is not an Attr constructor logclash knows")
		return
	}
	if k == kUnknown {
		a.skip(e.Pos(), "value of unknown kind ("+note+")")
		return
	}
	a.add(occurrence{path: path, kind: k, pos: a.pos(e.Pos()), lib: "slog", text: text, note: note})
}

// zap field constructors and the kind each writes with zap's JSON encoder.
var zapFieldKinds = map[string]Kind{
	"String": kString, "Stringp": kString, "Strings": kString, "ByteString": kString, "ByteStrings": kString,
	"Binary": kString, "Stringer": kString, "Stringers": kString, "Complex64": kString, "Complex128": kString,
	"Complex64p": kString, "Complex128p": kString, "Complex64s": kString, "Complex128s": kString,
	"NamedError": kString, "Errors": kObject, "Object": kObject, "Objects": kObject, "ObjectValues": kObject,
	"Bool": kBool, "Boolp": kBool, "Bools": kBool,
}

func init() {
	for _, n := range []string{"Int", "Int8", "Int16", "Int32", "Int64", "Uint", "Uint8", "Uint16", "Uint32", "Uint64", "Uintptr", "Float32", "Float64"} {
		zapFieldKinds[n] = kNumber
		zapFieldKinds[n+"p"] = kNumber
		zapFieldKinds[n+"s"] = kNumber
	}
}

const zapEncoderNote = "number with zap's production encoder, a string with the development encoder"

// zapFields reads zap.Field arguments.
func (a *analyzer) zapFields(args []ast.Expr, prefix, via string) {
	for _, arg := range args {
		if ns, isNS := zapNamespace(a.cur.info, arg); isNS {
			if ns == "" {
				a.skip(arg.Pos(), "zap.Namespace with a key that is not a constant string")
				return
			}
			prefix = join(prefix, ns)
			continue
		}
		a.zapField(arg, prefix, via)
	}
}

func (a *analyzer) zapField(e ast.Expr, prefix, via string) {
	call, ok := ast.Unparen(e).(*ast.CallExpr)
	var fn *types.Func
	if ok {
		fn = calleeFunc(a.cur.info, call)
	}
	if fn == nil || fn.Pkg() == nil || fn.Pkg().Path() != zapPkg {
		a.skip(e.Pos(), "zap.Field built elsewhere")
		return
	}
	name := fn.Name()
	if name == "Skip" {
		return
	}
	if name == "Error" {
		// zap.Error(err) always uses the key "error".
		if len(call.Args) == 1 {
			a.zapAdd(e, prefix, "error", kString, "error message", via)
		}
		return
	}
	if name == "Inline" {
		a.skip(e.Pos(), "zap.Inline adds fields logclash can't see")
		return
	}
	if len(call.Args) < 1 {
		return
	}
	key, isConst := constString(a.cur.info, call.Args[0])
	if !isConst {
		a.skip(e.Pos(), "key is not a constant string")
		return
	}
	switch name {
	case "Dict":
		if call.Ellipsis.IsValid() {
			a.skip(e.Pos(), "zap.Dict with fields passed on with ...")
			return
		}
		if len(call.Args) > 1 {
			a.zapAdd(e, prefix, key, kObject, "", via)
		}
		a.zapFields(call.Args[1:], join(prefix, key), via)
		return
	case "Duration", "Durationp", "Durations", "Time", "Timep", "Times":
		a.zapAdd(e, prefix, key, kNumber, zapEncoderNote, via)
		return
	case "Any":
		if len(call.Args) != 2 {
			return
		}
		k, note := zapAnyKind(a.typeOf(call.Args[1]))
		if k == kUnknown {
			a.skip(e.Pos(), "value of type "+a.typeText(a.typeOf(call.Args[1]))+" ("+note+")")
			return
		}
		a.zapAddText(e, prefix, key, k, note, via, a.exprText(e)+" ("+a.typeText(a.typeOf(call.Args[1]))+")")
		return
	case "Reflect":
		if len(call.Args) != 2 {
			return
		}
		k, note := jsonKind(a.typeOf(call.Args[1]), false)
		if k == kUnknown {
			a.skip(e.Pos(), "value of unknown kind ("+note+")")
			return
		}
		a.zapAdd(e, prefix, key, k, note, via)
		return
	}
	k, known := zapFieldKinds[name]
	if !known {
		a.skip(e.Pos(), "zap."+name+" is not a field constructor logclash knows")
		return
	}
	a.zapAdd(e, prefix, key, k, "", via)
}

func (a *analyzer) zapAdd(e ast.Expr, prefix, key string, k Kind, note, via string) {
	a.zapAddText(e, prefix, key, k, note, via, a.exprText(e))
}

func (a *analyzer) zapAddText(e ast.Expr, prefix, key string, k Kind, note, via, text string) {
	path := join(prefix, key)
	if prefix == "" && builtinKeys["zap"][key] {
		a.add(occurrence{path: path, kind: kUnknown, pos: a.pos(e.Pos()), lib: "zap", text: via + ": " + text, note: "builtin"})
	}
	a.add(occurrence{path: path, kind: k, pos: a.pos(e.Pos()), lib: "zap", text: via + ": " + text, note: note})
}

// sugarKV reads a SugaredLogger's loosely typed key-value pairs, where
// values go through zap.Any.
func (a *analyzer) sugarKV(args []ast.Expr, prefix, via string) {
	for i := 0; i < len(args); i++ {
		arg := args[i]
		t := a.typeOf(arg)
		if t == nil {
			a.skip(arg.Pos(), "argument has no type information")
			return
		}
		if isNamed(t, zapPkg, "Field") || isNamed(t, "go.uber.org/zap/zapcore", "Field") {
			if ns, isNS := zapNamespace(a.cur.info, arg); isNS {
				if ns == "" {
					a.skip(arg.Pos(), "zap.Namespace with a key that is not a constant string")
					return
				}
				prefix = join(prefix, ns)
				continue
			}
			a.zapField(arg, prefix, via)
			continue
		}
		if isString(t) || isUntypedString(t) {
			if i+1 >= len(args) {
				a.skip(arg.Pos(), "key with no value")
				return
			}
			val := args[i+1]
			i++
			key, isConst := constString(a.cur.info, arg)
			if !isConst {
				a.skip(arg.Pos(), "key is not a constant string")
				continue
			}
			vt := a.typeOf(val)
			k, note := zapAnyKind(vt)
			if k == kUnknown {
				a.skip(val.Pos(), "value of type "+a.typeText(vt)+" ("+note+")")
				continue
			}
			a.zapAddText(arg, prefix, key, k, note, via, fmt.Sprintf("%q, %s (%s)", key, a.exprText(val), a.typeText(vt)))
			continue
		}
		if _, isIface := t.Underlying().(*types.Interface); isIface {
			a.skip(arg.Pos(), "argument of interface type in a key position; keys and values after it can't be paired")
			return
		}
		a.skip(arg.Pos(), "argument in a key position is not a string or zap.Field")
		return
	}
}

func isUntypedString(t types.Type) bool {
	b, ok := types.Unalias(t).(*types.Basic)
	return ok && b.Kind() == types.UntypedString
}

// zapAnyKind returns the kind zap.Any picks for a static type. zap.Any
// matches exact built-in types first, so a named type like
// `type Code uint32` with a String method is logged as a string.
func zapAnyKind(t types.Type) (Kind, string) {
	if t == nil {
		return kUnknown, "no type information"
	}
	t = types.Unalias(t)
	if b, ok := t.(*types.Basic); ok {
		if b.Info()&types.IsComplex != 0 {
			return kString, ""
		}
		return basicKind(b)
	}
	if isNamed(t, "time", "Duration") || isNamed(t, "time", "Time") {
		return kNumber, zapEncoderNote
	}
	if _, ok := t.Underlying().(*types.Interface); ok {
		if hasMethod(t, "Error") && !hasMethod(t, "MarshalLogObject") && !hasMethod(t, "MarshalLogArray") {
			return kString, "error, logged as its message"
		}
		return kUnknown, "interface type, decided at run time"
	}
	switch u := t.(type) {
	case *types.Pointer:
		if b, ok := types.Unalias(u.Elem()).(*types.Basic); ok {
			return basicKind(b)
		}
		if isNamed(u.Elem(), "time", "Duration") || isNamed(u.Elem(), "time", "Time") {
			return kNumber, zapEncoderNote
		}
	case *types.Slice:
		if b, ok := types.Unalias(u.Elem()).(*types.Basic); ok {
			if b.Kind() == types.Uint8 {
				return kString, "[]byte, base64"
			}
			k, note := basicKind(b)
			return k, arrayNote(note)
		}
		if isNamed(u.Elem(), "time", "Duration") || isNamed(u.Elem(), "time", "Time") {
			return kNumber, "array, " + zapEncoderNote
		}
		if _, ok := u.Elem().Underlying().(*types.Interface); ok && hasMethod(u.Elem(), "Error") {
			return kObject, "array of errors"
		}
	}
	if hasMethod(t, "MarshalLogObject") {
		return kObject, "MarshalLogObject method"
	}
	if hasMethod(t, "MarshalLogArray") {
		return kUnknown, "MarshalLogArray method"
	}
	if hasMethod(t, "Error") {
		return kString, "error, logged as its message"
	}
	if hasMethod(t, "String") {
		return kString, "String method, used by zap.Any"
	}
	return jsonKind(t, false)
}

// logrusField reads logrus.WithField(key, value).
func (a *analyzer) logrusField(args []ast.Expr, prefix, via string) {
	if len(args) != 2 {
		return
	}
	key, isConst := constString(a.cur.info, args[0])
	if !isConst {
		a.skip(args[0].Pos(), "key is not a constant string")
		return
	}
	a.logrusValue(args[0].Pos(), join(prefix, key), key, prefix, args[1], via, fmt.Sprintf("%q, %s", key, a.exprText(args[1])))
}

// logrusFields reads logrus.WithFields(logrus.Fields{...}).
func (a *analyzer) logrusFields(args []ast.Expr, prefix, via string) {
	if len(args) != 1 {
		return
	}
	lit, ok := ast.Unparen(args[0]).(*ast.CompositeLit)
	if !ok {
		a.skip(args[0].Pos(), "logrus.Fields built elsewhere")
		return
	}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			continue
		}
		key, isConst := constString(a.cur.info, kv.Key)
		if !isConst {
			a.skip(kv.Key.Pos(), "key is not a constant string")
			continue
		}
		a.logrusValue(kv.Key.Pos(), join(prefix, key), key, prefix, kv.Value, via, fmt.Sprintf("%q: %s", key, a.exprText(kv.Value)))
	}
}

// logrusError reads logrus.WithError(err), which logs under the "error" key.
func (a *analyzer) logrusError(args []ast.Expr, prefix, via string) {
	if len(args) != 1 {
		return
	}
	a.add(occurrence{
		path: join(prefix, "error"),
		kind: kString,
		pos:  a.pos(args[0].Pos()),
		lib:  "logrus",
		text: via + ": WithError(" + a.exprText(args[0]) + ")",
		note: "error, logged as its message",
	})
}

func (a *analyzer) logrusValue(pos token.Pos, path, key, prefix string, val ast.Expr, via, text string) {
	if prefix == "" && builtinKeys["logrus"][key] {
		a.add(occurrence{path: path, kind: kUnknown, pos: a.pos(pos), lib: "logrus", text: via + ": " + text, note: "builtin"})
	}
	t := a.typeOf(val)
	k, note := logrusKind(t)
	if k == kUnknown {
		a.skip(val.Pos(), "value of type "+a.typeText(t)+" ("+note+")")
		return
	}
	a.add(occurrence{path: path, kind: k, pos: a.pos(pos), lib: "logrus", text: via + ": " + text + " (" + a.typeText(t) + ")", note: note})
}

// logrusKind returns the kind logrus's JSONFormatter writes for a value of
// type t. JSONFormatter converts error values to strings via Error(), then
// encodes everything else with encoding/json.
func logrusKind(t types.Type) (Kind, string) {
	if t == nil {
		return kUnknown, "no type information"
	}
	t = types.Unalias(t)
	if hasMethod(t, "Error") {
		return kString, "error, logged as its message"
	}
	return jsonKind(t, false)
}

// finding is one key path logged with more than one kind, or a key the
// handler writes itself.
type finding struct {
	path    string
	builtin bool
	lib     string
	kinds   map[Kind][]occurrence
}

func findClashes(occs []occurrence) []finding {
	byPath := map[string]map[Kind][]occurrence{}
	add := func(o occurrence) {
		m := byPath[o.path]
		if m == nil {
			m = map[Kind][]occurrence{}
			byPath[o.path] = m
		}
		m[o.kind] = append(m[o.kind], o)
	}
	seenBuiltin := map[string]*finding{}
	for _, o := range occs {
		if o.note == "builtin" {
			id := o.lib + "\x00" + o.path
			f := seenBuiltin[id]
			if f == nil {
				f = &finding{path: o.path, builtin: true, lib: o.lib, kinds: map[Kind][]occurrence{}}
				seenBuiltin[id] = f
			}
			f.kinds[kUnknown] = append(f.kinds[kUnknown], o)
			continue
		}
		add(o)
		// Every prefix of a dotted path is an object: log stores such as
		// Elasticsearch expand dots in keys into nested objects.
		parts := strings.Split(o.path, ".")
		for i := 1; i < len(parts); i++ {
			p := o
			p.path = strings.Join(parts[:i], ".")
			p.kind = kObject
			p.parent = o.path
			add(p)
		}
	}
	var out []finding
	for path, kinds := range byPath {
		if len(kinds) < 2 {
			continue
		}
		out = append(out, finding{path: path, kinds: kinds})
	}
	for _, f := range seenBuiltin {
		out = append(out, *f)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].builtin != out[j].builtin {
			return !out[i].builtin
		}
		return out[i].path < out[j].path
	})
	return out
}

func (r *result) rel(p token.Position) string {
	name := p.Filename
	if rel, err := filepath.Rel(r.base, name); err == nil && !strings.HasPrefix(rel, "..") {
		name = filepath.ToSlash(rel)
	}
	return fmt.Sprintf("%s:%d", name, p.Line)
}

func report(w io.Writer, label string, r *result, findings []finding, verbose bool) {
	keys := map[string]bool{}
	for _, o := range r.occs {
		if o.note != "builtin" {
			keys[o.path] = true
		}
	}
	var libs []string
	for _, lib := range []string{"slog", "zap", "logrus"} {
		if n := r.calls[lib]; n > 0 {
			libs = append(libs, plural(n, lib+" call", lib+" calls"))
		}
	}
	fmt.Fprintf(w, "logclash: %s\n", label)
	fmt.Fprintf(w, "  %s, %s, %s under %s\n", plural(r.packages, "package", "packages"), joinAnd(libs),
		plural(countTyped(r.occs), "typed value", "typed values"), plural(len(keys), "key", "keys"))
	if len(r.wrappers) > 0 {
		fmt.Fprintf(w, "  wrappers followed: %s\n", strings.Join(r.wrappers, ", "))
	}
	if len(r.unchecked) > 0 {
		fmt.Fprintf(w, "  not checked: %s whose key or type isn't known before run time", plural(len(r.unchecked), "value or call", "values or calls"))
		if !verbose {
			fmt.Fprint(w, " (-v lists them)")
		}
		fmt.Fprintln(w)
	}
	fmt.Fprintln(w)
	if len(findings) == 0 {
		fmt.Fprintln(w, "No clashes in the keys that were checked.")
	} else {
		if len(findings) == 1 {
			fmt.Fprintln(w, "1 finding")
		} else {
			fmt.Fprintf(w, "%d findings\n", len(findings))
		}
		for _, f := range findings {
			fmt.Fprintln(w)
			printFinding(w, r, f)
		}
	}
	if verbose && len(r.unchecked) > 0 {
		fmt.Fprintln(w)
		fmt.Fprintln(w, "Not checked:")
		u := append([]unchecked(nil), r.unchecked...)
		sort.SliceStable(u, func(i, j int) bool {
			if u[i].pos.Filename != u[j].pos.Filename {
				return u[i].pos.Filename < u[j].pos.Filename
			}
			return u[i].pos.Line < u[j].pos.Line
		})
		for _, x := range u {
			fmt.Fprintf(w, "  %s  %s\n", r.rel(x.pos), x.reason)
		}
	}
}

func countTyped(occs []occurrence) int {
	n := 0
	for _, o := range occs {
		if o.note != "builtin" && o.parent == "" {
			n++
		}
	}
	return n
}

func printFinding(w io.Writer, r *result, f finding) {
	if f.builtin {
		occ := f.kinds[kUnknown]
		places := "1 place"
		if len(occ) != 1 {
			places = fmt.Sprintf("%d places", len(occ))
		}
		writer := "log/slog's handlers"
		switch f.lib {
		case "zap":
			writer = "zap's JSON encoder"
		case "logrus":
			writer = "logrus's JSONFormatter"
		}
		fmt.Fprintf(w, "%q is written by %s and also logged by hand in %s\n", f.path, writer, places)
		printOccs(w, r, "", occ)
		switch f.lib {
		case "slog":
			fmt.Fprintf(w, "  With the default slog handlers the line then has two %q keys. JSON parsers disagree on which one wins, and some log stores reject the line. Rename the key, or nest it with slog.Group.\n", f.path)
		case "zap":
			fmt.Fprintf(w, "  With zap's production encoder config the line then has two %q keys. JSON parsers disagree on which one wins, and some log stores reject the line. Rename the key, or nest it with zap.Namespace or zap.Dict.\n", f.path)
		case "logrus":
			fmt.Fprintf(w, "  With logrus's default JSONFormatter the key is renamed to \"fields.%s\" to avoid colliding with the logger's own %q key. Rename the key so it isn't silently moved.\n", f.path, f.path)
		}
		return
	}
	var ks []Kind
	for k := range f.kinds {
		ks = append(ks, k)
	}
	sort.Slice(ks, func(i, j int) bool { return ks[i] < ks[j] })
	var names []string
	for _, k := range ks {
		names = append(names, article(k))
	}
	fmt.Fprintf(w, "%q is logged as %s\n", f.path, joinAnd(names))
	for _, k := range ks {
		printOccs(w, r, k.String(), f.kinds[k])
	}
	if f.kinds[kObject] != nil && len(ks) > 1 {
		fmt.Fprintln(w, "  A field can't be both an object and a value. Elasticsearch and OpenSearch reject the lines that disagree with the field's first mapping, and they treat a dot in a key as nesting.")
	} else {
		fmt.Fprintln(w, "  Log stores that set a field's type from the first value they see, such as Elasticsearch and OpenSearch, reject or drop the lines that disagree. Use one type for the key, or give the other one its own key.")
	}
}

func printOccs(w io.Writer, r *result, kind string, occ []occurrence) {
	sort.SliceStable(occ, func(i, j int) bool {
		if occ[i].pos.Filename != occ[j].pos.Filename {
			return occ[i].pos.Filename < occ[j].pos.Filename
		}
		return occ[i].pos.Line < occ[j].pos.Line
	})
	// One line per place; a key repeated in one place counts once.
	seen := map[string]bool{}
	var lines []string
	for _, o := range occ {
		text := o.text
		if o.parent != "" {
			text = fmt.Sprintf("%s (as the parent of %q)", text, o.parent)
		}
		if o.note != "" && o.note != "builtin" {
			text += ": " + o.note
		}
		line := fmt.Sprintf("%s  %s", r.rel(o.pos), text)
		if seen[line] {
			continue
		}
		seen[line] = true
		lines = append(lines, line)
	}
	pad := ""
	if kind != "" {
		pad = fmt.Sprintf("%-7s", kind) + " "
	}
	for i, l := range lines {
		if i == maxShown {
			fmt.Fprintf(w, "  %s and %d more\n", strings.Repeat(" ", len(pad)), len(lines)-maxShown)
			break
		}
		if i == 0 {
			fmt.Fprintf(w, "  %s%s\n", pad, l)
		} else {
			fmt.Fprintf(w, "  %s%s\n", strings.Repeat(" ", len(pad)), l)
		}
	}
}

func article(k Kind) string {
	switch k {
	case kObject:
		return "an object"
	default:
		return "a " + k.String()
	}
}

func joinAnd(s []string) string {
	switch len(s) {
	case 0:
		return ""
	case 1:
		return s[0]
	case 2:
		return s[0] + " and " + s[1]
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}

type jsonPlace struct {
	Pos  string `json:"pos"`
	Text string `json:"text"`
	Note string `json:"note,omitempty"`
	Of   string `json:"parent_of,omitempty"`
}

type jsonFinding struct {
	Key     string                 `json:"key"`
	Problem string                 `json:"problem"`
	Library string                 `json:"library,omitempty"`
	Kinds   map[string][]jsonPlace `json:"kinds,omitempty"`
	Places  []jsonPlace            `json:"places,omitempty"`
}

type jsonResult struct {
	Packages  int            `json:"packages"`
	Calls     map[string]int `json:"calls"`
	Typed     int            `json:"typed_values"`
	Wrappers  []string       `json:"wrappers"`
	Findings  []jsonFinding  `json:"findings"`
	Unchecked []jsonPlace    `json:"unchecked"`
}

func reportJSON(w io.Writer, r *result, findings []finding) error {
	place := func(o occurrence) jsonPlace {
		note := o.note
		if note == "builtin" {
			note = ""
		}
		return jsonPlace{Pos: r.rel(o.pos), Text: o.text, Note: note, Of: o.parent}
	}
	out := jsonResult{Packages: r.packages, Calls: r.calls, Typed: countTyped(r.occs), Wrappers: r.wrappers, Findings: []jsonFinding{}, Unchecked: []jsonPlace{}}
	if out.Wrappers == nil {
		out.Wrappers = []string{}
	}
	for _, f := range findings {
		jf := jsonFinding{Key: f.path}
		if f.builtin {
			jf.Problem = "builtin-key"
			jf.Library = f.lib
			for _, o := range f.kinds[kUnknown] {
				jf.Places = append(jf.Places, place(o))
			}
		} else {
			jf.Problem = "type-clash"
			jf.Kinds = map[string][]jsonPlace{}
			for k, occ := range f.kinds {
				for _, o := range occ {
					jf.Kinds[k.String()] = append(jf.Kinds[k.String()], place(o))
				}
			}
		}
		out.Findings = append(out.Findings, jf)
	}
	for _, u := range r.unchecked {
		out.Unchecked = append(out.Unchecked, jsonPlace{Pos: r.rel(u.pos), Text: u.reason})
	}
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}
