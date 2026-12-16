package idtui

// A guard for the scopes rerunPhrase reads.
//
// rerunPhrase says how often a call runs again from the implicit inputs the
// call carries: the inputs that key it to its client, its session or the call
// itself, and the arguments that decide which. The engine registers those in
// dagql and core/schema, with dagql.SessionScopedInput, dagql.RequestedCacheInput
// and dagql.PerCallWhen, and with the cases of sessionBoundInputs. One it adds
// and rerunPhrase does not read would make a call that runs again for every
// client look like an ordinary call, and the reason line would print what was
// new to it as the reason it ran.
//
// The test lists every one of those sites in the source, as text, and compares
// the list with scopeSites below. An added, removed or changed site fails the
// test. Each entry of scopeSites also says what rerunPhrase must answer for the
// input that site registers, and the test checks it. Nothing is resolved: a site
// is the file, the function or variable it is in, and the text of its argument.
// So that the key a site registers cannot change under it, the list also holds
// the text that defines an argument which is a variable (each statement of the
// function that assigns it) and the Name of a variable the site reads the name
// from (PerCallInput.Name and the like).
//
// To fix a failure, teach rerunPhrase the new input or argument, with a case in
// TestCacheReasonSaysWhyAnInputFromAScopedCallWasNew, and then change the entry.
// Never make the list match without doing both.

import (
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/dagger/dagger/dagql/call/callpbv1"
)

// scopeRegistrars are the functions whose calls register a scope.
var scopeRegistrars = []string{"SessionScopedInput", "RequestedCacheInput", "PerCallWhen"}

// scopeFile is one parsed source file.
type scopeFile struct {
	label string
	fset  *token.FileSet
	file  *ast.File
}

// parseScopeFile parses a file. src is its text, or nil to read it from filename.
func parseScopeFile(t *testing.T, label, filename string, src any) scopeFile {
	t.Helper()
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", filename, err)
	}
	return scopeFile{label, fset, file}
}

func (f scopeFile) text(t *testing.T, node ast.Node) string {
	t.Helper()
	var buf strings.Builder
	if err := format.Node(&buf, f.fset, node); err != nil {
		t.Fatalf("print %s: %v", f.label, err)
	}
	return buf.String()
}

// listScopeSites lists the sites in the files of one package, as lines:
//
//   - "file: where -> Registrar(argument)" for every call of a registrar, where
//     where is the function, or the variable whose initializer holds the call;
//   - "file: sessionBoundInputs -> case expression" for every case of that function;
//   - "file: where -> statement" for each statement of where that assigns a
//     variable passed to a registrar, and
//   - "file: var X -> Name: literal" for the variable X whose Name a registrar
//     argument or case reads (X.Name).
func listScopeSites(t *testing.T, files []scopeFile) []string {
	t.Helper()
	r := &scopeReader{t: t, named: map[string]bool{}}
	for _, f := range files {
		r.readFile(f)
	}
	r.readNames(files)
	return r.sites
}

// scopeReader collects the sites of one package.
type scopeReader struct {
	t     *testing.T
	sites []string
	// named are the variables whose Name a registrar argument or case reads.
	named map[string]bool
}

// readFile finds the sites in each function body and variable initializer of f.
func (r *scopeReader) readFile(f scopeFile) {
	for _, decl := range f.file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if decl.Body != nil {
				r.register(f, decl.Name.Name, decl.Body)
			}
		case *ast.GenDecl:
			for _, spec := range decl.Specs {
				if value, ok := spec.(*ast.ValueSpec); ok {
					r.registerValues(f, value)
				}
			}
		}
	}
}

// registerValues finds the sites in the initializers of a variable declaration.
// Each value belongs to the variable at its own position, unless one call gives
// them all.
func (r *scopeReader) registerValues(f scopeFile, value *ast.ValueSpec) {
	for i, expr := range value.Values {
		holder := value.Names[0]
		if len(value.Values) == len(value.Names) {
			holder = value.Names[i]
		}
		r.register(f, holder.Name, expr)
	}
}

// register finds the sites in one function body or variable initializer.
func (r *scopeReader) register(f scopeFile, where string, root ast.Node) {
	passed := map[string]bool{}
	ast.Inspect(root, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if name := calleeName(n); slices.Contains(scopeRegistrars, name) && len(n.Args) > 0 {
				r.sites = append(r.sites, f.label+": "+where+" -> "+name+"("+f.text(r.t, n.Args[0])+")")
				r.readName(n.Args[0], passed)
			}
		case *ast.CaseClause:
			if where == "sessionBoundInputs" {
				for _, expr := range n.List {
					r.sites = append(r.sites, f.label+": "+where+" -> case "+f.text(r.t, expr))
					r.readName(expr, passed)
				}
			}
		}
		return true
	})
	if len(passed) > 0 {
		r.assignments(f, where, root, passed)
	}
}

// calleeName is the name of the function a call calls, without its package.
func calleeName(call *ast.CallExpr) string {
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		return fn.Name
	case *ast.SelectorExpr:
		return fn.Sel.Name
	}
	return ""
}

// readName notes what a registrar argument or case reads its name from: a
// variable, whose assignments are listed (passed), or the Name of a package
// variable, which is listed (named).
func (r *scopeReader) readName(expr ast.Expr, passed map[string]bool) {
	switch expr := expr.(type) {
	case *ast.Ident:
		passed[expr.Name] = true
	case *ast.SelectorExpr:
		if x, ok := expr.X.(*ast.Ident); ok && expr.Sel.Name == "Name" {
			r.named[x.Name] = true
		}
	}
}

// assignments lists the statements that give a variable passed to a registrar
// its value.
func (r *scopeReader) assignments(f scopeFile, where string, root ast.Node, passed map[string]bool) {
	seen := map[string]bool{}
	ast.Inspect(root, func(n ast.Node) bool {
		stmt, assigned := assignment(n)
		if stmt != nil && slices.ContainsFunc(assigned, func(name string) bool { return passed[name] }) {
			if line := f.label + ": " + where + " -> " + f.text(r.t, stmt); !seen[line] {
				seen[line] = true
				r.sites = append(r.sites, line)
			}
		}
		return true
	})
}

// assignment is the node when it is a statement that gives variables a value,
// and the names of those variables.
func assignment(n ast.Node) (ast.Stmt, []string) {
	var assigned []string
	switch n := n.(type) {
	case *ast.AssignStmt:
		for _, lhs := range n.Lhs {
			if id, ok := lhs.(*ast.Ident); ok {
				assigned = append(assigned, id.Name)
			}
		}
		return n, assigned
	case *ast.DeclStmt:
		gen, ok := n.Decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			return nil, nil
		}
		for _, spec := range gen.Specs {
			for _, id := range spec.(*ast.ValueSpec).Names {
				assigned = append(assigned, id.Name)
			}
		}
		return n, assigned
	}
	return nil, nil
}

// readNames lists the Name of each variable a registrar reads the name from,
// and each such variable that has none.
func (r *scopeReader) readNames(files []scopeFile) {
	defined := map[string]bool{}
	for _, f := range files {
		for _, decl := range f.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.VAR {
				continue
			}
			for _, spec := range gen.Specs {
				r.nameOf(f, spec.(*ast.ValueSpec), defined)
			}
		}
	}
	for name := range r.named {
		if !defined[name] {
			r.sites = append(r.sites, "?: "+name+".Name is read, and no package variable of that name has a Name field")
		}
	}
}

// nameOf lists the Name of each variable of a declaration that a registrar
// reads the name from, and notes it in defined.
func (r *scopeReader) nameOf(f scopeFile, value *ast.ValueSpec, defined map[string]bool) {
	for i, id := range value.Names {
		lit, ok := valueAt(value, i).(*ast.CompositeLit)
		if !r.named[id.Name] || !ok {
			continue
		}
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if key, ok := kv.Key.(*ast.Ident); ok && key.Name == "Name" {
				r.sites = append(r.sites, f.label+": var "+id.Name+" -> Name: "+f.text(r.t, kv.Value))
				defined[id.Name] = true
			}
		}
	}
}

func valueAt(spec *ast.ValueSpec, i int) ast.Expr {
	if i < len(spec.Values) {
		return spec.Values[i]
	}
	return nil
}

// repositorySites lists the sites in the non-test files of one directory of
// this repository. dir is relative to the test's directory, and label is how the
// directory reads in a site.
func repositorySites(t *testing.T, dir, label string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	var files []scopeFile
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		files = append(files, parseScopeFile(t, path.Join(label, name), filepath.Join(dir, name), nil))
	}
	if len(files) == 0 {
		t.Fatalf("no Go files in %s: the guard is blind", dir)
	}
	return listScopeSites(t, files)
}

// scopeSiteDiff compares the sites found with the sites expected, as multisets.
func scopeSiteDiff(found, expected []string) (added, removed []string) {
	remaining := slices.Clone(expected)
	for _, site := range found {
		if i := slices.Index(remaining, site); i >= 0 {
			remaining = slices.Delete(remaining, i, i+1)
		} else {
			added = append(added, site)
		}
	}
	return added, remaining
}

func scopeCall(args []*callpbv1.Argument, implicit ...*callpbv1.Argument) *callpbv1.Call {
	return &callpbv1.Call{Args: args, ImplicitInputs: implicit}
}

func scopeFlag(name string, value bool) *callpbv1.Argument {
	return &callpbv1.Argument{Name: name, Value: &callpbv1.Literal{Value: &callpbv1.Literal_Bool{Bool: value}}}
}

func wantRerun(t *testing.T, call *callpbv1.Call, want string) {
	t.Helper()
	if got := rerunPhrase(call); got != want {
		t.Errorf("rerunPhrase says %q, want %q", got, want)
	}
}

// builtinScope checks an input that always keys a call to one scope.
func builtinScope(name, want string) func(*testing.T) {
	return func(t *testing.T) {
		wantRerun(t, scopeCall(nil, implicitArg(name, "a-key")), want)
	}
}

// requestedScope checks the input of a boolean argument that is per client, and
// per call when the argument is true.
func requestedScope(arg string) func(*testing.T) {
	return func(t *testing.T) {
		name := "cacheAsRequested:" + arg
		wantRerun(t, scopeCall([]*callpbv1.Argument{scopeFlag(arg, false)}, implicitArg(name, "a-key")), runsEveryClient)
		wantRerun(t, scopeCall([]*callpbv1.Argument{scopeFlag(arg, true)}, implicitArg(name, "a-key")), runsEveryCall)
	}
}

// liveScope checks that an argument asks a per-client lookup to be live: per
// call when it is true, and unchanged when it is false.
func liveScope(arg string) func(*testing.T) {
	return func(t *testing.T) {
		wantRerun(t, scopeCall([]*callpbv1.Argument{scopeFlag(arg, false)}, implicitArg("cachePerClient", "a-key")), runsEveryClient)
		wantRerun(t, scopeCall([]*callpbv1.Argument{scopeFlag(arg, true)}, implicitArg("cachePerClient", "a-key")), runsEveryCall)
	}
}

// lockedScope checks an input that is per client while it has a value, and keys
// the call to nothing while it is empty.
func lockedScope(t *testing.T) {
	name := "cachePerClientLock:ref"
	wantRerun(t, scopeCall(nil, implicitArg(name, "a-key")), runsEveryClient)
	wantRerun(t, scopeCall(nil, implicitArg(name, "")), "")
}

// sessionScope checks an input that is per session while it has a value.
func sessionScope(t *testing.T) {
	wantRerun(t, scopeCall(nil, implicitArg("fromSessionScope", "a-key")), runsEverySession)
	wantRerun(t, scopeCall(nil, implicitArg("fromSessionScope", "")), "")
}

// scopeSites are the registrations the repository makes, each with what
// rerunPhrase answers for the input it registers.
var scopeSites = []struct {
	site  string
	check func(*testing.T)
}{
	// The inputs that always key a call to a scope, and where they are named.
	{"dagql/cache_call_scope.go: sessionBoundInputs -> case PerCallInput.Name", builtinScope("cachePerCall", runsEveryCall)},
	{"dagql/cache_call_scope.go: sessionBoundInputs -> case PerSessionInput.Name", builtinScope("cachePerSession", runsEverySession)},
	{"dagql/cache_call_scope.go: sessionBoundInputs -> case PerClientInput.Name", builtinScope("cachePerClient", runsEveryClient)},
	{`dagql/cache_inputs.go: var PerCallInput -> Name: "cachePerCall"`, nil},
	{`dagql/cache_inputs.go: var PerSessionInput -> Name: "cachePerSession"`, nil},
	{`dagql/cache_inputs.go: var PerClientInput -> Name: "cachePerClient"`, nil},

	// RequestedCacheInput registers cacheAsRequested:<argument>.
	{`dagql/cache_inputs.go: RequestedCacheInput -> name := "cacheAsRequested:" + argName`, nil},
	{"dagql/cache_inputs.go: RequestedCacheInput -> SessionScopedInput(name)", requestedScope("anyArgument")},
	{`core/schema/address.go: addressRequestedCacheInput -> RequestedCacheInput("noCache")`, requestedScope("noCache")},
	{`core/schema/host.go: Install -> RequestedCacheInput("noCache")`, requestedScope("noCache")},
	{`core/schema/host.go: Install -> RequestedCacheInput("noCache")`, requestedScope("noCache")},
	{`core/schema/host.go: Install -> RequestedCacheInput("noCache")`, requestedScope("noCache")},

	// An image tag is per session.
	{`core/schema/container.go: var fromSessionScopeInput -> Name: "fromSessionScope"`, nil},
	{"core/schema/container.go: init -> SessionScopedInput(fromSessionScopeInput.Name)", sessionScope},

	// The git lookups register cachePerClientLock:<argument>, and noLock makes
	// them live.
	{`core/schema/git.go: gitLockScopedInput -> name := "cachePerClientLock:" + argName`, nil},
	{"core/schema/git.go: gitLockScopedInput -> name, ok := args[argName].(dagql.String)", nil},
	{"core/schema/git.go: gitLockScopedInput -> SessionScopedInput(name)", lockedScope},
	{`core/schema/git.go: gitLiveInput -> PerCallWhen("noLock")`, liveScope("noLock")},
}

// TestRerunPhraseReadsEveryScopeTheRepositoryRegisters fails when a site that
// registers a scope is added, removed or changed, and when rerunPhrase does not
// give the answer an entry states.
func TestRerunPhraseReadsEveryScopeTheRepositoryRegisters(t *testing.T) {
	found := append(repositorySites(t, "..", "dagql"), repositorySites(t, filepath.Join("..", "..", "core", "schema"), "core/schema")...)
	expected := make([]string, len(scopeSites))
	for i, entry := range scopeSites {
		expected[i] = entry.site
	}
	added, removed := scopeSiteDiff(found, expected)
	for _, site := range added {
		t.Errorf("a registration is new or changed: %s\n"+
			"\tteach rerunPhrase the input it registers and add the site to scopeSites", site)
	}
	for _, site := range removed {
		t.Errorf("a registration is gone, moved or changed: %s\n"+
			"\tcheck that rerunPhrase still matches the engine and update scopeSites", site)
	}

	for _, entry := range scopeSites {
		if entry.check != nil {
			t.Run(entry.site, entry.check)
		}
	}
}

// TestScopeSitesAreListedAsText runs the reader on source of its own, so that a
// form it would miss in the repository is proven here.
func TestScopeSitesAreListedAsText(t *testing.T) {
	src := `package x

var PerCallInput = ImplicitInput{Name: "cachePerCall"}
var PerSessionInput = ImplicitInput{Name: "cachePerSession"}
var scopedVar = dagql.ImplicitInput{Name: "varScope", Resolver: nil}

var live = dagql.PerCallWhen("refresh", dagql.PerClientInput)
var wrapped = wrap(dagql.RequestedCacheInput("noCache"))
var multi, other = dagql.PerCallWhen("first", x), dagql.PerCallWhen("second", y)
var one, two = dagql.PerCallWhen("tuple", z)

func init() { dagql.SessionScopedInput(scopedVar.Name) }

func (s *schema) Install() {
	dagql.RequestedCacheInput("fromMethod")
}

func closure(argName string) {
	name := "prefix:" + argName
	run(func() {
		name := "inner"
		dagql.SessionScopedInput(name)
	})
	SessionScopedInput(name + "!")
	other.Call("not a registration")
}

func declared() {
	var key = "declared:"
	dagql.SessionScopedInput(key)
}

func sessionBoundInputs(inputs []int) bool {
	switch input {
	case PerCallInput.Name, PerSessionInput.Name:
		return true
	}
	return false
}

func elsewhere() {
	switch input {
	case NotListed.Name:
	}
}
`
	got := listScopeSites(t, []scopeFile{parseScopeFile(t, "x.go", "x.go", src)})
	want := []string{
		`x.go: live -> PerCallWhen("refresh")`,
		`x.go: wrapped -> RequestedCacheInput("noCache")`,
		`x.go: multi -> PerCallWhen("first")`,
		`x.go: other -> PerCallWhen("second")`,
		`x.go: one -> PerCallWhen("tuple")`,
		`x.go: init -> SessionScopedInput(scopedVar.Name)`,
		`x.go: Install -> RequestedCacheInput("fromMethod")`,
		`x.go: closure -> SessionScopedInput(name)`,
		`x.go: closure -> name := "prefix:" + argName`,
		`x.go: closure -> name := "inner"`,
		`x.go: closure -> SessionScopedInput(name + "!")`,
		`x.go: declared -> SessionScopedInput(key)`,
		`x.go: declared -> var key = "declared:"`,
		`x.go: sessionBoundInputs -> case PerCallInput.Name`,
		`x.go: sessionBoundInputs -> case PerSessionInput.Name`,
		`x.go: var scopedVar -> Name: "varScope"`,
		`x.go: var PerCallInput -> Name: "cachePerCall"`,
		`x.go: var PerSessionInput -> Name: "cachePerSession"`,
	}
	if added, removed := scopeSiteDiff(got, want); len(added) > 0 || len(removed) > 0 {
		t.Errorf("sites differ\nunexpected: %q\nmissing: %q", added, removed)
	}

	// A name read from a variable that has no Name to read is a site that
	// fails the comparison, not one that is skipped.
	got = listScopeSites(t, []scopeFile{parseScopeFile(t, "y.go", "y.go", "package y\nfunc init() { dagql.SessionScopedInput(missing.Name) }\n")})
	if len(got) != 2 || !strings.HasPrefix(got[1], "?: missing.Name is read") {
		t.Errorf("sites: %q", got)
	}
}

func TestScopeSiteDiffSeesEveryChange(t *testing.T) {
	expected := []string{"a", "b", "b", "c"}
	for _, tc := range []struct {
		name           string
		found          []string
		added, removed []string
	}{
		{"the same", []string{"c", "b", "a", "b"}, nil, nil},
		{"one added", []string{"a", "b", "b", "c", "d"}, []string{"d"}, nil},
		{"one removed", []string{"a", "b", "c"}, nil, []string{"b"}},
		{"one changed", []string{"a", "b", "b", "c2"}, []string{"c2"}, []string{"c"}},
		{"one more of the same", []string{"a", "b", "b", "b", "c"}, []string{"b"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			added, removed := scopeSiteDiff(tc.found, expected)
			if !slices.Equal(added, tc.added) || !slices.Equal(removed, tc.removed) {
				t.Errorf("added %q removed %q, want %q and %q", added, removed, tc.added, tc.removed)
			}
		})
	}
}
