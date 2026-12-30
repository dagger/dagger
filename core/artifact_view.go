package core

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/dagger/dagger/core/artifact"
	"github.com/dagger/dagger/core/artifact/flattening"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
)

const artifactViewField = "__withArtifactView"

// Stored fields belong to the source object. A view wraps that object but does
// not publish a second tree of its inline fields. Derive their SDK call frames
// from the source, then apply the active view to each stored reference.
func artifactViewSourceCall(ctx context.Context, frame *dagql.ResultCall) (*dagql.ResultCall, *dagql.ResultCallRef, error) {
	var source *dagql.ResultCallRef
	for frame != nil && frame.Field == artifactViewField && frame.Receiver != nil {
		source = frame.Receiver
		var err error
		frame, err = artifactViewRefCall(ctx, source)
		if err != nil {
			return nil, nil, err
		}
	}
	return frame, source, nil
}

// artifactViewRefCall returns the call that made the result ref refers to, or
// nil for no ref.
func artifactViewRefCall(ctx context.Context, ref *dagql.ResultCallRef) (*dagql.ResultCall, error) {
	switch {
	case ref == nil:
		return nil, nil
	case ref.Call != nil:
		return ref.Call, nil
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	return cache.ResultCallByResultID(ctx, "", ref.ResultID)
}

type artifactViewRule struct {
	MatrixKeys bool `json:",omitempty"`
	Dimension  string
	Type       string
	Keys       []string
	UniqueType bool
}

func (r artifactViewRule) equal(other artifactViewRule) bool {
	return r.MatrixKeys == other.MatrixKeys && r.Dimension == other.Dimension && r.Type == other.Type &&
		r.UniqueType == other.UniqueType && slices.Equal(r.Keys, other.Keys)
}

type artifactViewState struct {
	Rules []artifactViewRule
	Paths []artifactViewPath
	// Selected keys by the producer's origin, so selections survive scoped
	// calls and later sessions.
	Selections map[string][]string
	// ByContent holds selected keys by the fields that made a collection and
	// then by what it holds, for the collections that helpers made and those
	// that hold the same: the cache can take equal ones for each other. See
	// artifactViewProducer and artifactViewHeld.
	ByContent map[string]map[string][]string
}

// An origin says who produced a result, so that discovery and every later
// lookup, in this session or another, compute the same one. It is the recipe of
// the result's call with view wrappers and implicit inputs removed, and the
// module identified by its content. Implicit inputs scope a call's cache, so
// they can differ in every session and under a view.
//
// A core object with a content digest, such as a Directory given to a function,
// is identified by that content in place of the calls that made it, which can
// name the commit or the path of a checkout. A module object and a Workspace are
// identified by their calls: a module object's content can follow what a view
// kept, and can be learned after the view recorded it, and a Workspace's content
// can be its commit.
//
// A result can learn its content after a view has recorded it, so a bound root
// is compared byRecipe, which keeps implicit inputs and leaves content out.
//
// artifactViewOrigins computes origins for one discovery or lookup, whose
// results share most of their calls. The zero value is ready.
type artifactViewOrigins struct {
	// byRecipe makes an origin the recipe digest of the call without view
	// wrappers.
	byRecipe bool
	results  sync.Map // result ID -> origin digest.Digest
}

func (o *artifactViewOrigins) of(ctx context.Context, result dagql.AnyResult) (string, error) {
	// Deriving the recipe digest first rejects a cyclic recipe, which the walk
	// below does not guard against.
	if _, err := result.RecipeDigest(ctx); err != nil {
		return "", err
	}
	frame, err := result.ResultCall()
	if err != nil {
		return "", err
	}
	origin, err := o.ofCall(ctx, frame, map[*dagql.ResultCall]digest.Digest{})
	return origin.String(), err
}

// ofCall returns the origin of frame. seen holds the origins of the calls this
// walk has met, for the ones carried inline, which have no result ID.
func (o *artifactViewOrigins) ofCall(ctx context.Context, frame *dagql.ResultCall, seen map[*dagql.ResultCall]digest.Digest) (digest.Digest, error) {
	if origin, ok := seen[frame]; ok {
		return origin, nil
	}
	var origin digest.Digest
	var err error
	if frame.Field == artifactViewField && frame.Receiver != nil {
		origin, err = o.ofRef(ctx, frame.Receiver, seen)
	} else {
		var content digest.Digest
		if !o.byRecipe {
			content, err = artifactViewContent(ctx, frame)
			if err != nil {
				return "", err
			}
		}
		if content != "" {
			origin = hashutil.HashStrings(frame.Type.NamedType, content.String())
		} else {
			producer := &dagql.ResultCall{
				Kind: frame.Kind, SyntheticOp: frame.SyntheticOp, Field: frame.Field, Type: frame.Type,
				View: frame.View, Nth: frame.Nth, Receiver: frame.Receiver, Module: frame.Module, Args: frame.Args,
			}
			if o.byRecipe {
				producer.ImplicitInputs = frame.ImplicitInputs
			}
			origin, err = producer.DigestWithInputs(func(ref *dagql.ResultCallRef) (digest.Digest, error) {
				// A module is what it implements, not how this session loaded it:
				// loading a local module is scoped to the client.
				if !o.byRecipe && frame.Module != nil && ref == frame.Module.ResultRef {
					module, err := artifactViewRefCall(ctx, ref)
					if err != nil {
						return "", err
					}
					return module.ContentPreferredDigest(ctx)
				}
				return o.ofRef(ctx, ref, seen)
			})
		}
	}
	if err != nil {
		return "", err
	}
	seen[frame] = origin
	return origin, nil
}

// artifactViewContent returns the content digest that identifies what frame
// made, or "" if frame has to be identified by the call.
func artifactViewContent(ctx context.Context, frame *dagql.ResultCall) (digest.Digest, error) {
	content := frame.ContentDigest()
	if content == "" || frame.Type == nil {
		return "", nil
	}
	srv, err := CurrentDagqlServer(ctx)
	if err != nil {
		return "", err
	}
	// The types of other modules' objects need not be installed here, so only
	// a type known to be a core one counts.
	objectType, ok := srv.ObjectType(frame.Type.NamedType)
	if !ok {
		return "", nil
	}
	switch objectType.Typed().(type) {
	case *ModuleObject, *Workspace:
		return "", nil
	}
	return content, nil
}

func (o *artifactViewOrigins) ofRef(ctx context.Context, ref *dagql.ResultCallRef, seen map[*dagql.ResultCall]digest.Digest) (digest.Digest, error) {
	if ref.Call == nil {
		if origin, ok := o.results.Load(ref.ResultID); ok {
			return origin.(digest.Digest), nil
		}
	}
	frame, err := artifactViewRefCall(ctx, ref)
	if err != nil {
		return "", err
	}
	origin, err := o.ofCall(ctx, frame, seen)
	if err != nil {
		return "", err
	}
	if ref.Call == nil {
		o.results.Store(ref.ResultID, origin)
	}
	return origin, nil
}

// Paths identify collection dimensions across calls on scoped receivers.
// Arguments select instances within a dimension, so they are not part of a path.
type artifactViewPath struct {
	CollectionType string
	Dimension      string
	Root           string
	Fields         []artifactViewPathField
	Install        string   `json:",omitempty"`
	Route          []string `json:",omitempty"`
}

type artifactViewPathField struct {
	Name string
	Type string
}

// matches reports whether frame made a collection on p.
func (p artifactViewPath) matches(ctx context.Context, origins *artifactViewOrigins, frame *dagql.ResultCall) (bool, error) {
	for _, field := range p.Fields {
		source, _, err := artifactViewSourceCall(ctx, frame)
		if err != nil {
			return false, err
		}
		if source == nil || source.Field != field.Name || source.Type.NamedType != field.Type {
			return false, nil
		}
		frame, err = artifactViewRefCall(ctx, source.Receiver)
		if err != nil {
			return false, err
		}
	}
	root, _, err := artifactViewSourceCall(ctx, frame)
	if err != nil || root == nil {
		return p.Root == "", err
	}
	origin, err := origins.ofCall(ctx, root, map[*dagql.ResultCall]digest.Digest{})
	return origin.String() == p.Root, err
}

func (v *ArtifactView) addPaths(ctx context.Context, roots []*Artifact) error {
	origins := artifactViewOrigins{byRecipe: true}
	for _, root := range roots {
		path, err := artifactViewNodePath(ctx, &origins, root.Node)
		if err != nil {
			return err
		}
		v.state.Paths = append(v.state.Paths, path)
	}
	slices.SortFunc(v.state.Paths, func(a, b artifactViewPath) int { return strings.Compare(a.Dimension, b.Dimension) })
	return nil
}

// artifactViewNodePath is the path of the collection whose items node is. The
// origins must be byRecipe.
func artifactViewNodePath(ctx context.Context, origins *artifactViewOrigins, item *ModTreeNode) (artifactViewPath, error) {
	path := artifactViewPath{Dimension: item.CollectionDimension.Identifier, CollectionType: item.CollectionDimension.CollectionType, Route: item.CollectionRoute, Install: item.CollectionInstall}
	for node := item.Parent; node != nil; node = node.Parent {
		if node.RootValue != nil {
			origin, err := origins.of(ctx, node.RootValue)
			if err != nil {
				return path, err
			}
			path.Root = origin
			break
		}
		name := node.Name
		constructor := node.Parent == nil || (node.Parent.Module.Self() == nil && node.Parent.RootValue == nil && node.Parent.Type.Self() == nil)
		if constructor {
			name = node.Module.Self().ConstructorName()
		}
		path.Fields = append(path.Fields, artifactViewPathField{Name: name, Type: node.Type.Self().ToType().Name()})
		if constructor {
			break
		}
	}
	return path, nil
}

// ArtifactView is a filter on collections. It never changes, and everything
// that carries one state shares one view.
type ArtifactView struct {
	state artifactViewState
	// encoded is state as JSON: the input that rebuilds the view, and its
	// identity.
	encoded string
}

// artifactViewContentKey keys an object's view in its collected content.
const artifactViewContentKey = "__daggerArtifactView"

// collectContent collects the view's state, which is all that it is.
func (v *ArtifactView) collectContent(content *CollectedContent) error {
	return content.CollectJSONable(v.state)
}

type artifactViewInput struct {
	State dagql.String
}

func (artifactViewInput) TypeName() string { return "ArtifactViewInput" }

// artifactViews maps an encoded state to its view while anything holds it.
var artifactViews sync.Map // string -> weak.Pointer[ArtifactView]

// newArtifactView returns the view of state, which the caller must not change
// afterwards.
func newArtifactView(state artifactViewState) (*ArtifactView, error) {
	encoded, err := json.Marshal(state)
	if err != nil {
		return nil, err
	}
	return shareArtifactView(&ArtifactView{state: state, encoded: string(encoded)}), nil
}

// loadArtifactView returns the view of an encoded state, decoding it only when
// no view of it is held.
func loadArtifactView(encoded string) (*ArtifactView, error) {
	if held, ok := artifactViews.Load(encoded); ok {
		if view := held.(weak.Pointer[ArtifactView]).Value(); view != nil {
			return view, nil
		}
	}
	view := &ArtifactView{encoded: encoded}
	if err := json.Unmarshal([]byte(encoded), &view.state); err != nil {
		return nil, err
	}
	return shareArtifactView(view), nil
}

// shareArtifactView returns the view already held for view's state, or else
// view, which is then held for that state.
func shareArtifactView(view *ArtifactView) *ArtifactView {
	pointer := weak.Make(view)
	for {
		held, found := artifactViews.LoadOrStore(view.encoded, pointer)
		if !found {
			runtime.AddCleanup(view, func(encoded string) {
				artifactViews.CompareAndDelete(encoded, pointer)
			}, view.encoded)
			return view
		}
		if existing := held.(weak.Pointer[ArtifactView]).Value(); existing != nil {
			return existing
		}
		artifactViews.CompareAndDelete(view.encoded, held)
	}
}

func (v *ArtifactView) input() (dagql.InputObject[artifactViewInput], error) {
	var zero dagql.InputObject[artifactViewInput]
	input, err := zero.Decoder().DecodeInput(map[string]any{"state": v.encoded})
	if err != nil {
		return zero, err
	}
	return input.(dagql.InputObject[artifactViewInput]), nil
}

func (v *ArtifactView) Apply(ctx context.Context, srv *dagql.Server, result dagql.AnyObjectResult) (dagql.AnyObjectResult, error) {
	obj, ok := dagql.UnwrapAs[*ModuleObject](result)
	if !ok || obj.ArtifactView != nil && obj.ArtifactView.encoded == v.encoded {
		return result, nil
	}
	input, err := v.input()
	if err != nil {
		return nil, err
	}
	var scoped dagql.AnyObjectResult
	err = srv.Select(dagql.WithResultScope(ctx, nil), result, &scoped, dagql.Selector{
		Field: artifactViewField, Args: []dagql.NamedInput{{Name: "view", Value: input}},
	})
	return scoped, err
}

// ApplyToID records the view as a deferred field selection. Resolving the
// module schema is allowed; evaluating the referenced object's producer is not.
func (v *ArtifactView) ApplyToID(ctx context.Context, srv *dagql.Server, id *call.ID) (*call.ID, error) {
	if id == nil {
		return nil, fmt.Errorf("cannot scope a nil object ID")
	}
	if id.IsHandle() {
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return nil, err
		}
		// The handle's own call: a session's lookup can pick another route's
		// result with equal content. The caller holds the handle's result.
		id, err = cache.RecipeIDByResultID(ctx, "", id.EngineResultID())
		if err != nil {
			return nil, err
		}
	}
	class, _, found, err := srv.ObjectTypeAndServerForID(dagql.WithResultScope(ctx, nil), id)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("cannot resolve lazy object type %s", id.Type().NamedType())
	}
	if _, ok := class.Typed().(*ModuleObject); !ok {
		return id, nil
	}
	input, err := v.input()
	if err != nil {
		return nil, err
	}
	wrap := func(source *call.ID, implicit ...*call.Argument) *call.ID {
		return source.Append(id.Type().ToAST(), artifactViewField,
			call.WithModule(id.Module()),
			call.WithArgs(call.NewArgument("view", input.ToLiteral(), false)),
			call.WithImplicitInputs(implicit...))
	}
	// An existing wrapper of this view stays, whatever it recorded as it ran.
	if id.Field() == artifactViewField && wrap(id.Receiver(), id.ImplicitInputs()...).Digest() == id.Digest() {
		return id, nil
	}
	// Loading this runs the field again, which records what the view selects.
	return wrap(id, call.NewArgument("artifactViewType", call.NewLiteralString(class.TypeName()), false)), nil
}

func (obj *ModuleObject) ResultScope() dagql.ResultScope {
	if obj.ArtifactView == nil {
		return nil
	}
	return obj.ArtifactView
}

func (obj *ModuleObject) artifactViewField() (dagql.Field[*ModuleObject], error) {
	module, provider, err := NewUserMod(obj.Module).FieldModule()
	if err != nil {
		return dagql.Field[*ModuleObject]{}, err
	}
	return dagql.Field[*ModuleObject]{
		Spec: &dagql.FieldSpec{
			Name: artifactViewField, Type: obj, Module: module, ModuleProvider: provider,
			// What the view keeps of a collection is one of the inputs.
			FollowsFromInputs: true,
			GetDynamicInput: func(ctx context.Context, self dagql.AnyResult, args map[string]dagql.Input, _ call.View, req *dagql.CallRequest) error {
				// Views carry concrete installed SDK types. Equal source content
				// under another installation name cannot reuse this result.
				if err := req.SetImplicitInput(ctx, "artifactViewType", dagql.String(obj.TypeDef.Name)); err != nil {
					return err
				}
				if obj.TypeDef.Collection == nil || !obj.TypeDef.Collection.Enabled {
					return nil
				}
				// Nor can equal receivers share a subset when the view selects
				// different keys of them, as it can on two routes.
				view, err := artifactViewArg(args)
				if err != nil {
					return err
				}
				receiver, ok := self.(dagql.ObjectResult[*ModuleObject])
				if !ok {
					return fmt.Errorf("artifact view receiver: expected %T, got %T", receiver, self)
				}
				// Reading enum keys needs a current call.
				keys, filtered, err := view.keptKeys(dagql.ContextWithCall(ctx, req.ResultCall), receiver)
				if err != nil {
					return err
				}
				var selection []string // nil leaves the receiver unfiltered
				if filtered {
					selection = make([]string, len(keys))
					for i, key := range keys {
						selection[i] = key.text
					}
				}
				encoded, err := json.Marshal(selection)
				if err != nil {
					return err
				}
				return req.SetImplicitInput(ctx, "artifactViewSelection", dagql.String(encoded))
			},
			Args: dagql.NewInputSpecs(dagql.InputSpec{Name: "view", Type: dagql.InputObject[artifactViewInput]{}}),
		},
		Func: func(ctx context.Context, self dagql.ObjectResult[*ModuleObject], args map[string]dagql.Input, _ call.View) (dagql.AnyResult, error) {
			view, err := artifactViewArg(args)
			if err != nil {
				return nil, err
			}
			return applyModuleObjectView(ctx, self, view)
		},
	}, nil
}

// artifactViewArg is the view a call of artifactViewField applies.
func artifactViewArg(args map[string]dagql.Input) (*ArtifactView, error) {
	input, ok := args["view"].(dagql.InputObject[artifactViewInput])
	if !ok {
		return nil, fmt.Errorf("artifact view argument: got %T", args["view"])
	}
	return loadArtifactView(input.Value.State.String())
}

// A base records collection ancestry. Subsets and author state changes retain
// it, so aliases must also have the same current fields.
func sameArtifactViewCollection(left, right dagql.AnyResult) (bool, error) {
	a, ok := dagql.UnwrapAs[*ModuleObject](left)
	if !ok || a.TypeDef.Collection == nil || !a.TypeDef.Collection.Enabled {
		return false, nil
	}
	b, ok := dagql.UnwrapAs[*ModuleObject](right)
	if !ok || a.TypeDef.Name != b.TypeDef.Name {
		return false, nil
	}
	leftBase, rightBase := left, right
	if a.CollectionBase != nil {
		leftBase = a.CollectionBase
	}
	if b.CollectionBase != nil {
		rightBase = b.CollectionBase
	}
	leftID, err := leftBase.ID()
	if err != nil {
		return false, err
	}
	rightID, err := rightBase.ID()
	if err != nil {
		return false, err
	}
	if leftID.EngineResultID() != rightID.EngineResultID() {
		return false, nil
	}
	changed, err := changedStateFields(a.Fields, b.Fields)
	if err != nil {
		return false, err
	}
	members, err := a.TypeDef.CollectionMembers()
	if err != nil {
		return false, err
	}
	for _, field := range changed {
		// The engine fills delta metadata during SDK conversion.
		if members.Delta == nil || field != members.Delta.OriginalName {
			return false, nil
		}
	}
	return true, nil
}

// collectionSelection finds what v selected of a collection: by its call, or
// else by what it holds among the collections that the same fields made. The
// second lookup finds what discovery selected where the cache gave it an equal
// collection that another call of those fields made, such as one of an earlier
// session. Only it reads what result holds, which is costly.
func (v *ArtifactView) collectionSelection(ctx context.Context, origins *artifactViewOrigins, result dagql.AnyResult) ([]string, bool, error) {
	if len(v.state.Selections) == 0 {
		return nil, false, nil
	}
	origin, err := origins.of(ctx, result)
	if err != nil {
		return nil, false, err
	}
	keys, found := v.state.Selections[origin]
	if found || len(v.state.ByContent) == 0 {
		return keys, found, nil
	}
	frame, err := result.ResultCall()
	if err != nil {
		return nil, false, err
	}
	producer, err := artifactViewProducer(ctx, frame)
	if err != nil {
		return nil, false, err
	}
	byHeld, ok := v.state.ByContent[producer]
	if !ok {
		return nil, false, nil
	}
	held, err := artifactViewHeld(ctx, result)
	if err != nil {
		return nil, false, err
	}
	keys, found = byHeld[held]
	return keys, found, nil
}

// contentSelection finds what v selected of the collections that hold what
// result holds, whichever fields made them: the cache can give discovery the
// equal collection of another helper. It is the last way to find a collection,
// because it can also find the keys of a route that only holds the same.
func (v *ArtifactView) contentSelection(ctx context.Context, result dagql.AnyResult) ([]string, bool, error) {
	if len(v.state.ByContent) == 0 {
		return nil, false, nil
	}
	held, err := artifactViewHeld(ctx, result)
	if err != nil {
		return nil, false, err
	}
	var keys []string
	var found bool
	for _, byHeld := range v.state.ByContent {
		if other, ok := byHeld[held]; ok {
			keys, found = artifactViewKeyUnion(keys, other), true
		}
	}
	return keys, found, nil
}

func artifactViewKeyUnion(a, b []string) []string {
	keys := slices.Concat(a, b)
	slices.Sort(keys)
	return slices.Compact(keys)
}

// artifactViewProducer names the fields that made the result of frame, without
// their arguments or view wrappers. Unlike an origin, it stays the same when an
// edit changes what those fields were given.
func artifactViewProducer(ctx context.Context, frame *dagql.ResultCall) (string, error) {
	var fields []string
	for frame != nil {
		source, _, err := artifactViewSourceCall(ctx, frame)
		if err != nil {
			return "", err
		}
		if source == nil {
			break
		}
		var typeName string
		if source.Type != nil {
			typeName = source.Type.NamedType
		}
		fields = append(fields, source.Field+":"+typeName)
		frame, err = artifactViewRefCall(ctx, source.Receiver)
		if err != nil {
			return "", err
		}
	}
	return strings.Join(fields, " "), nil
}

// artifactViewHeld returns the digest of what the module object result holds,
// or "" for any other value. It is the content digest that a function which
// takes a Workspace declares for the object it returns. The cache takes results
// with equal content digests for each other, so discovery can get a collection
// that another call made. The digest is computed rather than read, because a
// helper's object has none until that function has returned.
//
// It also returns "" where the content cannot be collected: the collection is
// then found by its call and path alone.
func artifactViewHeld(ctx context.Context, result dagql.AnyResult) (string, error) {
	obj, ok := dagql.UnwrapAs[*ModuleObject](result)
	if !ok {
		return "", nil
	}
	held := NewCollectedContent(new(dagql.HeldDigests))
	typ := &ModuleObjectType{mod: obj.Module, typeDef: obj.TypeDef}
	if err := typ.CollectContent(dagql.WithResultScope(ctx, nil), result, held); err != nil {
		if ctx.Err() != nil {
			return "", context.Cause(ctx)
		}
		slog.WarnContext(ctx, "cannot collect the content of a filtered collection", "type", obj.TypeDef.Name, "error", err)
		return "", nil
	}
	return held.Digest().String(), nil
}

func applyModuleObjectView(ctx context.Context, self dagql.ObjectResult[*ModuleObject], view *ArtifactView) (dagql.AnyResult, error) {
	copy := *self.Self()
	copy.Fields = maps.Clone(self.Self().Fields)
	copy.ArtifactView = view
	if copy.TypeDef.Collection != nil && copy.TypeDef.Collection.Enabled {
		keys, filtered, err := view.keptKeys(ctx, self)
		if err != nil {
			return nil, err
		}
		if filtered {
			subset, err := copy.collectionSubset(ctx, keys)
			if err != nil {
				return nil, err
			}
			copy = *subset
		}
	}
	scoped, err := dagql.NewResultForCurrentCall(ctx, &copy)
	if err != nil {
		return nil, err
	}
	// The server that selects the view may not have self's type in its schema,
	// so it could not tell that a bare result is an object.
	return self.ObjectType().New(scoped)
}

// keptKeys returns the keys of the collection self that v keeps, and false if
// v leaves self unfiltered.
func (v *ArtifactView) keptKeys(ctx context.Context, self dagql.ObjectResult[*ModuleObject]) ([]collectionKey, bool, error) {
	obj := self.Self()
	var origins artifactViewOrigins
	selected, bound, err := v.collectionSelection(ctx, &origins, self)
	if err != nil {
		return nil, false, err
	}
	var matchingRules []artifactViewRule
	var route artifactViewPath
	if !bound {
		// Deriving the recipe digest first rejects a cyclic recipe.
		if _, err := self.RecipeDigest(ctx); err != nil {
			return nil, false, err
		}
		frame, err := self.ResultCall()
		if err != nil {
			return nil, false, err
		}
		recipes := artifactViewOrigins{byRecipe: true}
		for _, path := range v.state.Paths {
			matches, err := path.matches(ctx, &recipes, frame)
			if err != nil {
				return nil, false, err
			}
			if !matches {
				continue
			}
			// Known unfiltered paths must not use another dimension's rule.
			for _, rule := range v.state.Rules {
				if rule.Dimension == path.Dimension || rule.Dimension == path.CollectionType {
					route, bound = path, true
					matchingRules = append(matchingRules, rule)
				}
			}
			if !bound {
				return nil, false, nil
			}
			break
		}
	}
	// A value's own selection takes precedence over the keys kept on its
	// base to let module code construct aliases and derived collections.
	if !bound && obj.CollectionBase != nil {
		selected, bound, err = v.collectionSelection(ctx, &origins, obj.CollectionBase)
		if err != nil {
			return nil, false, err
		}
	}
	if !bound {
		selected, bound, err = v.contentSelection(ctx, self)
		if err != nil {
			return nil, false, err
		}
	}
	if !bound && obj.CollectionBase != nil {
		selected, bound, err = v.contentSelection(ctx, obj.CollectionBase)
		if err != nil {
			return nil, false, err
		}
	}
	if !bound {
		for _, rule := range v.state.Rules {
			if rule.Type != obj.TypeDef.Name {
				continue
			}
			if !rule.UniqueType {
				return nil, false, fmt.Errorf("cannot map new collection %s to a dimension: its type occurs on multiple paths", obj.TypeDef.Name)
			}
			matchingRules = append(matchingRules, rule)
			bound = true
		}
	}
	if !bound {
		return nil, false, nil
	}
	keys, err := obj.collectionKeys(ctx)
	if err != nil {
		return nil, false, err
	}
	return slices.DeleteFunc(keys, func(key collectionKey) bool {
		if len(matchingRules) == 0 {
			return !slices.Contains(selected, key.text)
		}
		return slices.ContainsFunc(matchingRules, func(rule artifactViewRule) bool {
			coordinate := flattening.RoutedKey(route.Route, key.text)
			if rule.MatrixKeys && route.Install != "" {
				coordinate = route.Install + "." + coordinate
			}
			return !slices.Contains(rule.Keys, coordinate)
		})
	}), true, nil
}

// SetCollectionRoots retains discovery paths independently of static filters.
func (a *Artifacts) SetCollectionRoots(entries []*Artifact) {
	a.CollectionRoots = nil
	seen := map[*ModTreeNode]bool{}
	for _, entry := range entries {
		for node := entry.Node; node != nil; node = node.Parent {
			if node.CollectionDimension == nil || seen[node] {
				continue
			}
			seen[node] = true
			root := *entry
			root.Node = node
			a.CollectionRoots = append(a.CollectionRoots, root.Clone())
		}
	}
}

type artifactViewDiscoveryKey struct{}
type artifactViewDiscovery struct {
	mu      sync.Mutex
	rules   []artifactViewRule
	sources []*artifactViewSource
	origins artifactViewOrigins
}

// A source can supply both a selected value and the base needed to construct
// other values. Only aliases with the same current state share selected keys.
type artifactViewSource struct {
	result dagql.AnyObjectResult
	// identity is result's, taken before the discovery lock so that choosing
	// among aliases never computes one under it.
	identity artifactViewIdentity
	// values are the identities of the values that were selected from.
	values   []artifactViewIdentity
	selected map[string][]string
	required map[string][]string
}

// artifactViewIdentity is what a lookup finds a discovered collection by: its
// origin and, for a helper's collection and those that hold the same, what made
// it and what it holds.
type artifactViewIdentity struct {
	origin string
	made   artifactViewMade
	// result is the collection, to read what it holds after discovery.
	result dagql.AnyObjectResult
}

// artifactViewMade is the fields that made a collection and what it holds.
type artifactViewMade struct {
	producer, held string
}

// identity identifies result, a collection on path, for the view that
// discovery builds. A lookup finds a collection that the fields of path made by
// its call or its path. Any other one is a helper's, or another call's equal
// one, and counts what it holds too, if its producer declared its content: only
// then does the cache take it for one of an equal content, and elsewhere the
// content of what it holds can differ in every session.
func (d *artifactViewDiscovery) identity(ctx context.Context, result dagql.AnyObjectResult, path artifactViewPath) (artifactViewIdentity, error) {
	identity := artifactViewIdentity{result: result}
	var err error
	identity.origin, err = d.origins.of(ctx, result)
	if err != nil {
		return identity, err
	}
	frame, err := result.ResultCall()
	if err != nil {
		return identity, err
	}
	if !frame.IdentifiedByContentAlone() {
		return identity, nil
	}
	onPath, err := path.matches(ctx, &artifactViewOrigins{byRecipe: true}, frame)
	if err != nil || onPath {
		return identity, err
	}
	producer, err := artifactViewProducer(ctx, frame)
	if err != nil {
		return identity, err
	}
	held, err := artifactViewHeld(ctx, result)
	if held != "" {
		identity.made = artifactViewMade{producer: producer, held: held}
	}
	return identity, err
}

// identities are those of the sources and of the values selected from them.
func (d *artifactViewDiscovery) identities() []*artifactViewIdentity {
	var identities []*artifactViewIdentity
	for _, source := range d.sources {
		identities = append(identities, &source.identity)
		for i := range source.values {
			identities = append(identities, &source.values[i])
		}
	}
	return identities
}

// identifyEqual says what made and what is held by the collections that hold
// what a helper's collection of the same fields can hold, whether or not their
// own producer declared it, as a route that is the helper itself does not. The
// cache takes them for each other. Discovery that met no helper reads nothing.
func (d *artifactViewDiscovery) identifyEqual(ctx context.Context) error {
	identities := d.identities()
	producers := map[string]bool{}
	for _, identity := range identities {
		if identity.made != (artifactViewMade{}) {
			producers[identity.made.producer] = true
		}
	}
	if len(producers) == 0 {
		return nil
	}
	byOrigin := map[string]artifactViewMade{}
	for _, identity := range identities {
		if identity.made != (artifactViewMade{}) || identity.result == nil {
			continue
		}
		made, known := byOrigin[identity.origin]
		if !known {
			frame, err := identity.result.ResultCall()
			if err != nil {
				return err
			}
			producer, err := artifactViewProducer(ctx, frame)
			if err != nil {
				return err
			}
			if producers[producer] {
				held, err := artifactViewHeld(ctx, identity.result)
				if err != nil {
					return err
				}
				if held != "" {
					made = artifactViewMade{producer: producer, held: held}
				}
			}
			byOrigin[identity.origin] = made
		}
		identity.made = made
	}
	return nil
}

// record selects the keys of node's collection value by their coordinates on
// node's route. One value can be on several routes of one rule: it keeps the
// keys that any of them selects. Different rules for one value intersect.
func (d *artifactViewDiscovery) record(ctx context.Context, result dagql.AnyObjectResult, node *ModTreeNode, keys []collectionKey) error {
	var selected []string
	var matching []artifactViewRule
	for _, rule := range d.rules {
		if dimensionMatches(node.CollectionDimension, rule.Dimension) {
			matching = append(matching, rule)
		}
	}
	for _, key := range keys {
		if len(matching) > 0 && !slices.ContainsFunc(matching, func(rule artifactViewRule) bool {
			return !slices.Contains(rule.Keys, node.filterKey(key.text, rule.MatrixKeys))
		}) {
			selected = append(selected, key.text)
		}
	}

	filtered := len(matching) > 0
	value := result
	var base dagql.AnyObjectResult
	if obj, ok := dagql.UnwrapAs[*ModuleObject](result); ok && obj.CollectionBase != nil {
		srv, err := CurrentDagqlServer(ctx)
		if err != nil {
			return err
		}
		base, err = srv.ToSelectable(dagql.WithResultScope(ctx, nil), obj.CollectionBase)
		if err != nil {
			return err
		}
		same, err := sameArtifactViewCollection(result, base)
		if err != nil {
			return err
		}
		if same {
			result = base
		}
	}
	// Everything that reads no discovery state is computed before taking the
	// lock: many receivers record at once, and each holds the lock only for
	// the bookkeeping below.
	path, err := artifactViewNodePath(ctx, &artifactViewOrigins{byRecipe: true}, node)
	if err != nil {
		return err
	}
	identity, err := d.identity(ctx, result, path)
	if err != nil {
		return err
	}
	// The value and its base are often the recorded result itself, whose
	// identity need not be computed again.
	identityOf := func(other dagql.AnyObjectResult) (artifactViewIdentity, error) {
		same, err := sameArtifactViewResult(ctx, result, other)
		if err != nil || same {
			return identity, err
		}
		return d.identity(ctx, other, path)
	}
	var valueIdentity, baseIdentity artifactViewIdentity
	if filtered {
		valueIdentity, err = identityOf(value)
		if err != nil {
			return err
		}
		if base != nil {
			baseIdentity, err = identityOf(base)
			if err != nil {
				return err
			}
		}
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	source, err := d.recordSource(result, identity)
	if err != nil {
		return err
	}
	if filtered {
		dimension := matching[0].Dimension
		artifactViewAddSelection(source.selected, dimension, selected)
		artifactViewAddSelection(source.required, dimension, selected)
		source.values = append(source.values, valueIdentity)
		if base != nil {
			// Base keys support evaluation; they must not widen the value's selection.
			dependency, err := d.recordSource(base, baseIdentity)
			if err != nil {
				return err
			}
			artifactViewAddSelection(dependency.required, dimension, selected)
		}
	}
	return nil
}

// sameArtifactViewResult reports whether left and right are one object made by
// one call.
func sameArtifactViewResult(ctx context.Context, left, right dagql.AnyObjectResult) (bool, error) {
	if left.Unwrap() != right.Unwrap() {
		return false, nil
	}
	leftDigest, err := left.RecipeDigest(ctx)
	if err != nil {
		return false, err
	}
	rightDigest, err := right.RecipeDigest(ctx)
	return leftDigest == rightDigest, err
}

// buildView freezes discovery into one lookup table per kind of identity. Base
// requirements are defaults; each producer's own selection takes precedence.
// Sources that share an origin hold equal content or differ only in what the
// origin leaves out, and sources that share what made them and what they hold
// are taken for each other by the cache, so they share the union of their keys,
// under each of their origins too.
func (d *artifactViewDiscovery) buildView(ctx context.Context, roots []*Artifact) (*ArtifactView, error) {
	view := &ArtifactView{state: artifactViewState{Rules: d.rules}}
	if err := view.addPaths(ctx, roots); err != nil {
		return nil, err
	}
	if err := d.identifyEqual(ctx); err != nil {
		return nil, err
	}
	view.state.Selections = artifactViewSelections(d.sources, func(identity artifactViewIdentity) string { return identity.origin })
	byMade := artifactViewSelections(d.sources, func(identity artifactViewIdentity) artifactViewMade { return identity.made })
	view.state.ByContent = map[string]map[string][]string{}
	for made, keys := range byMade {
		if view.state.ByContent[made.producer] == nil {
			view.state.ByContent[made.producer] = map[string][]string{}
		}
		view.state.ByContent[made.producer][made.held] = keys
	}
	// A lookup can be given the result of any of their calls.
	for _, identity := range d.identities() {
		if keys, ok := byMade[identity.made]; ok {
			view.state.Selections[identity.origin] = artifactViewKeyUnion(view.state.Selections[identity.origin], keys)
		}
	}
	return newArtifactView(view.state)
}

// artifactViewSelections returns the keys of the sources by the part of their
// identities that by picks. An identity without that part is left out.
func artifactViewSelections[ID comparable](sources []*artifactViewSource, by func(artifactViewIdentity) ID) map[ID][]string {
	required := map[ID]map[string][]string{}
	selected := map[ID]map[string][]string{}
	add := func(to map[ID]map[string][]string, identity artifactViewIdentity, rules map[string][]string) {
		id := by(identity)
		var none ID
		if id == none || len(rules) == 0 {
			return
		}
		if to[id] == nil {
			to[id] = map[string][]string{}
		}
		for dimension, keys := range rules {
			artifactViewAddSelection(to[id], dimension, keys)
		}
	}
	for _, source := range sources {
		add(required, source.identity, source.required)
		for _, value := range source.values {
			add(selected, value, source.selected)
		}
	}
	keys := map[ID][]string{}
	for _, ids := range []map[ID]map[string][]string{required, selected} {
		for id, rules := range ids {
			keys[id] = artifactViewSelectionKeys(rules)
		}
	}
	return keys
}

func artifactViewAddSelection(rules map[string][]string, dimension string, selected []string) {
	keys := append(slices.Clone(rules[dimension]), selected...)
	slices.Sort(keys)
	rules[dimension] = slices.Compact(keys)
}

func artifactViewSelectionKeys(rules map[string][]string) []string {
	var keys []string
	for i, dimension := range slices.Sorted(maps.Keys(rules)) {
		if i == 0 {
			keys = slices.Clone(rules[dimension])
		} else {
			keys = slices.DeleteFunc(keys, func(key string) bool {
				return !slices.Contains(rules[dimension], key)
			})
		}
	}
	return keys
}

// recordSource groups aliases by their current state. The caller holds d.mu
// and passes result's identity.
func (d *artifactViewDiscovery) recordSource(result dagql.AnyObjectResult, identity artifactViewIdentity) (*artifactViewSource, error) {
	for _, source := range d.sources {
		same, err := sameArtifactViewCollection(source.result, result)
		if err != nil {
			return nil, err
		}
		if same {
			// Choose the same representative regardless of discovery order
			// and session: the one with the lowest origin.
			if identity.origin < source.identity.origin {
				source.result, source.identity = result, identity
			}
			return source, nil
		}
	}
	source := &artifactViewSource{result: result, identity: identity, selected: map[string][]string{}, required: map[string][]string{}}
	d.sources = append(d.sources, source)
	return source, nil
}

func (a *Artifacts) viewDiscovery() (*artifactViewDiscovery, error) {
	bound, err := a.BindDimensions()
	if err != nil {
		return nil, err
	}
	d := &artifactViewDiscovery{}
	for _, filter := range bound.Selector.Dimensions {
		if filter.Keys == nil || artifact.IsStaticDimension(filter.Dimension) {
			continue
		}
		for _, dimension := range a.AllDimensions {
			if dimensionMatches(dimension, filter.Dimension) {
				keys := slices.Clone(filter.Keys)
				slices.Sort(keys)
				sameType := 0
				for _, candidate := range a.AllDimensions {
					if candidate.CollectionType == dimension.CollectionType {
						sameType++
					}
				}
				d.rules = append(d.rules, artifactViewRule{
					Dimension: filter.Dimension, Type: dimension.CollectionType, MatrixKeys: filter.MatrixKeys,
					Keys: slices.Compact(keys), UniqueType: filter.Dimension == dimension.CollectionType || sameType == 1,
				})
				break
			}
		}
	}
	slices.SortFunc(d.rules, func(a, b artifactViewRule) int {
		return strings.Compare(a.Dimension, b.Dimension)
	})
	return d, nil
}

type persistedArtifactView struct {
	State artifactViewState
}

func (v *ArtifactView) encode() *persistedArtifactView {
	if v == nil {
		return nil
	}
	return &persistedArtifactView{State: v.state}
}

func (p *persistedArtifactView) decode() (*ArtifactView, error) {
	if p == nil {
		return nil, nil
	}
	return newArtifactView(p.State)
}
