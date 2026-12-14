package core

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/stretchr/testify/require"
	"github.com/vektah/gqlparser/v2/ast"
)

// receiverTestObject is a value of any of the types of receiverTestTree.
type receiverTestObject struct {
	typeName string
	path     string
}

func (obj *receiverTestObject) Type() *ast.Type {
	return &ast.Type{NamedType: obj.typeName, NonNull: true}
}

// receiverTestTree serves the schema of a bound module tree like that of a Go
// module's tests: packages, a collection, whose items have tests, a collection,
// whose items have a check that takes the packages. The "broken" package has no
// tests, and says how many times it was asked. It records the calls made, and
// what each check was given.
type receiverTestTree struct {
	ctx context.Context

	mu      sync.Mutex
	calls   map[string]int
	given   []string
	refused int

	checks []*Artifact
}

func newReceiverTestTree(t *testing.T) *receiverTestTree {
	t.Helper()
	tree := &receiverTestTree{calls: map[string]int{}}

	ctx := engine.ContextWithClientMetadata(t.Context(), &engine.ClientMetadata{ClientID: "receivers", SessionID: "receivers"})
	cache, err := dagql.NewCache(ctx, "", nil, nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cache.CloseDiscardingPersistence()) })
	ctx = dagql.ContextWithCache(ctx, cache)
	srv := newCoreDagqlServerForTest(t, &Query{})
	installTypeDefTestClasses(srv)

	classes := map[string]dagql.Class[*receiverTestObject]{}
	for _, name := range []string{"App", "Packages", "Package", "Tests", "Test", "Result"} {
		class := dagql.NewClass(srv, dagql.ClassOpts[*receiverTestObject]{Typed: &receiverTestObject{typeName: name}})
		srv.InstallObject(class)
		classes[name] = class
	}
	field := func(on, name, returns, doNotCache string, args []dagql.InputSpec, resolve func(self dagql.ObjectResult[*receiverTestObject], args map[string]dagql.Input) (string, error)) {
		classes[on].Install(dagql.Field[*receiverTestObject]{
			Spec: &dagql.FieldSpec{Name: name, Type: &receiverTestObject{typeName: returns}, Args: dagql.NewInputSpecs(args...), DoNotCache: doNotCache},
			Func: func(ctx context.Context, self dagql.ObjectResult[*receiverTestObject], args map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
				path, err := resolve(self, args)
				if err != nil {
					return nil, err
				}
				return dagql.NewObjectResultForCurrentCall(ctx, srv, &receiverTestObject{typeName: returns, path: path})
			},
		})
	}
	key := []dagql.InputSpec{{Name: "key", Type: dagql.String("")}}
	child := func(name string) func(dagql.ObjectResult[*receiverTestObject], map[string]dagql.Input) (string, error) {
		return func(self dagql.ObjectResult[*receiverTestObject], args map[string]dagql.Input) (string, error) {
			path := self.Self().path + "/" + name
			if key, ok := args["key"]; ok {
				path += "[" + string(key.(dagql.String)) + "]"
			}
			return path, nil
		}
	}
	field("App", "packages", "Packages", "", nil, child("packages"))
	field("Packages", "get", "Package", "", key, child("get"))
	field("Package", "tests", "Tests", "", nil, func(self dagql.ObjectResult[*receiverTestObject], _ map[string]dagql.Input) (string, error) {
		if strings.Contains(self.Self().path, "[broken]") {
			tree.mu.Lock()
			defer tree.mu.Unlock()
			tree.refused++
			return "", fmt.Errorf("package has no tests (asked %d)", tree.refused)
		}
		return self.Self().path + "/tests", nil
	})
	field("Tests", "get", "Test", "", key, child("get"))
	field("Test", "check", "Result", "records what it is given on every call", []dagql.InputSpec{{Name: "selection", Type: dagql.AnyID{}}},
		func(self dagql.ObjectResult[*receiverTestObject], args map[string]dagql.Input) (string, error) {
			receiver, err := self.ID()
			if err != nil {
				return "", err
			}
			selection, err := args["selection"].(dagql.AnyID).ID()
			if err != nil {
				return "", err
			}
			tree.mu.Lock()
			defer tree.mu.Unlock()
			tree.given = append(tree.given, fmt.Sprintf("%s: receiver %d, selection %d", self.Self().path, receiver.EngineResultID(), selection.EngineResultID()))
			return self.Self().path + "/check", nil
		})
	// not a dagql.Func, which would take the type of a nil receiverTestObject
	srv.Root().ObjectType().Extend(dagql.FieldSpec{Name: "app", Type: &receiverTestObject{typeName: "App"}, Args: dagql.NewInputSpecs()},
		func(ctx context.Context, _ dagql.AnyResult, _ map[string]dagql.Input) (dagql.AnyResult, error) {
			return dagql.NewObjectResultForCurrentCall(ctx, srv, &receiverTestObject{typeName: "App", path: "app"})
		})
	ctx = dagql.ContextWithServer(ctx, srv)

	var app dagql.AnyObjectResult
	require.NoError(t, srv.Select(ctx, srv.Root(), &app, dagql.Selector{Field: "app"}))
	srv.Around(func(ctx context.Context, req *dagql.CallRequest) (context.Context, func(dagql.AnyResult, bool, *error)) {
		tree.mu.Lock()
		defer tree.mu.Unlock()
		tree.calls[req.ReceiverTypeName+"."+req.Field]++
		return ctx, dagql.NoopDone
	})
	tree.ctx = ctx

	// The typedefs of the same schema.
	ofObject := func(obj *ObjectTypeDef) dagql.ObjectResult[*TypeDef] {
		object := newTypeDefDetachedResult(t, srv, obj.Name+"Object", obj)
		return newTypeDefDetachedResult(t, srv, obj.Name+"Type", (&TypeDef{}).WithObjectTypeDef(object))
	}
	str := newTypeDefDetachedResult(t, srv, "string", (&TypeDef{}).WithKind(TypeDefKindString))
	list := newTypeDefDetachedResult(t, srv, "stringList", &ListTypeDef{ElementTypeDef: str})
	keys := newTypeDefDetachedResult(t, srv, "keys", (&TypeDef{}).WithListOf(list))
	collection := func(name string, item dagql.ObjectResult[*TypeDef]) dagql.ObjectResult[*TypeDef] {
		obj := NewObjectTypeDef(name, "", nil)
		obj.Collection = &CollectionConfig{Enabled: true}
		obj.Fields = dagql.ObjectResultArray[*FieldTypeDef]{newTypeDefDetachedResult(t, srv, name+"Keys", &FieldTypeDef{Name: "keys", OriginalName: "Keys", TypeDef: keys})}
		arg := newTypeDefDetachedResult(t, srv, name+"Key", &FunctionArg{Name: "name", OriginalName: "name", TypeDef: str})
		obj.Functions = dagql.ObjectResultArray[*Function]{newTypeDefDetachedResult(t, srv, name+"Get", &Function{Name: "get", OriginalName: "Get", ReturnType: item, Args: dagql.ObjectResultArray[*FunctionArg]{arg}})}
		return ofObject(obj)
	}
	testObj := NewObjectTypeDef("Test", "", nil)
	testType := ofObject(testObj)
	testsType := collection("Tests", testType)
	packageType := ofObject(NewObjectTypeDef("Package", "", nil))
	packagesType := collection("Packages", packageType)
	selection := newTypeDefDetachedResult(t, srv, "selection", NewFunctionArg("selection", packagesType, "", nil, "", "", nil, nil))
	testObj.Functions = dagql.ObjectResultArray[*Function]{newTypeDefDetachedResult(t, srv, "check", &Function{
		Name: "check", OriginalName: "Check", IsCheck: true, ReturnType: testType, Args: dagql.ObjectResultArray[*FunctionArg]{selection},
	})}

	root := &ModTreeNode{Name: "app", Parent: &ModTreeNode{}, RootValue: app, Type: ofObject(NewObjectTypeDef("App", "", nil))}
	packageDimension, testDimension := &ArtifactDimension{Identifier: "package"}, &ArtifactDimension{Identifier: "test"}
	packages := &ModTreeNode{Name: "packages", Parent: root, Type: packagesType}
	for _, pkg := range []string{"a", "b", "broken"} {
		packageNode := &ModTreeNode{Name: "get", Parent: packages, Type: packageType, CollectionDimension: packageDimension, CollectionKey: &pkg}
		tests := &ModTreeNode{Name: "tests", Parent: packageNode, Type: testsType}
		for _, test := range []string{"x", "y", "z"} {
			testNode := &ModTreeNode{Name: "get", Parent: tests, Type: testType, CollectionDimension: testDimension, CollectionKey: &test}
			// Every artifact has its own copy of its node chain.
			tree.checks = append(tree.checks, (&Artifact{Node: &ModTreeNode{Name: "check", Parent: testNode}}).Clone())
		}
	}
	return tree
}

// evaluate evaluates every check at once, and returns each one's result or
// error, what each was given, and the calls made.
func (tree *receiverTestTree) evaluate(ctx context.Context) (results []string, given []string, calls map[string]int) {
	tree.mu.Lock()
	tree.calls, tree.given, tree.refused = map[string]int{}, nil, 0
	tree.mu.Unlock()
	results = make([]string, len(tree.checks))
	var wg sync.WaitGroup
	for i, check := range tree.checks {
		wg.Go(func() {
			var result dagql.AnyObjectResult
			if err := check.Evaluate(ctx, &result); err != nil {
				results[i] = "error: " + err.Error()
				return
			}
			results[i] = result.Unwrap().(*receiverTestObject).path
		})
	}
	wg.Wait()
	return results, tree.given, tree.calls
}

func TestArtifactSharedCollections(t *testing.T) {
	tree := newReceiverTestTree(t)

	// Evaluated one by one, each check selects its whole path, and its
	// argument's path, from the root.
	results, given, calls := tree.evaluate(tree.ctx)
	require.Equal(t, "app/packages/get[a]/tests/get[x]/check", results[0])
	require.Len(t, given, 6)
	require.Equal(t, 9+6, calls["App.packages"])

	sharedResults, sharedGiven, sharedCalls := tree.evaluate(WithSharedArtifactCollections(tree.ctx))
	require.Equal(t, results[:6], sharedResults[:6])
	// The broken package's checks fail as they did, all with the error of the
	// one time its tests were asked for.
	asked := regexp.MustCompile(`asked \d+`)
	for i := 6; i < 9; i++ {
		require.Equal(t, asked.ReplaceAllString(results[i], "asked 1"), sharedResults[i])
	}
	// Each check has the same member as its receiver, and the same collection
	// as its argument, as before.
	require.ElementsMatch(t, given, sharedGiven)
	require.Equal(t, 1, sharedCalls["App.packages"])
	// Once for each package's tests, the broken package's included.
	require.Equal(t, 3, sharedCalls["Packages.get"])
	require.Equal(t, 3, sharedCalls["Package.tests"])
	require.Equal(t, 6, sharedCalls["Tests.get"])
	require.Equal(t, 6, sharedCalls["Test.check"])
}
