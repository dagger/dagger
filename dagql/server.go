package dagql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"time"
	"weak"

	"github.com/99designs/gqlgen/graphql"
	"github.com/99designs/gqlgen/graphql/errcode"
	"github.com/99designs/gqlgen/graphql/handler"
	"github.com/99designs/gqlgen/graphql/handler/extension"
	"github.com/99designs/gqlgen/graphql/handler/lru"
	"github.com/99designs/gqlgen/graphql/handler/transport"
	"github.com/dagger/dagger/engine"
	"github.com/iancoleman/strcase"
	"github.com/opencontainers/go-digest"
	"github.com/sourcegraph/conc/pool"
	"github.com/vektah/gqlparser/v2/ast"
	"github.com/vektah/gqlparser/v2/gqlerror"
	"github.com/vektah/gqlparser/v2/parser"
	"github.com/vektah/gqlparser/v2/validator"
	validatorcore "github.com/vektah/gqlparser/v2/validator/core"
	"github.com/vektah/gqlparser/v2/validator/rules"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/util/sortutil"
)

// Server represents a GraphQL server whose schema is dynamically modified at
// runtime.
type Server struct {
	// self is a weak pointer to this server, made once and shared by its
	// classes so they can invalidate the schema cache without keeping the
	// server alive.
	self weak.Pointer[Server]

	root           AnyObjectResult
	telemetry      AroundFunc
	objects        map[string]ObjectType
	interfaces     map[string]*Interface
	scalars        map[string]ScalarType
	scalarFilters  map[string]ViewFilter
	typeDefs       map[string]TypeDef
	typeDefFilters map[string]ViewFilter
	directives     map[string]DirectiveSpec

	schemaASTCache *SchemaASTCache
	schemaLock     *sync.Mutex

	// handler serves this server's schema over HTTP. It's built on the first
	// request and shared by every request after it.
	handler     *handler.Server
	handlerOnce *sync.Once

	installLock  *sync.RWMutex
	installHooks []InstallHook

	// interfacesDirty is set when an install changes the set of objects or
	// interfaces, and cleared when interface implementations are reconciled.
	// Reconciliation is deferred until the type system is next read (see
	// reconcileInterfaceImplsIfDirty) so a burst of installs reconciles once,
	// against the complete schema, rather than once per install.
	interfacesDirty bool

	// View is the default view that is applied to queries on this server.
	//
	// WARNING: this is *not* the view of the current query (for that, inspect
	// the current id)
	View call.View

	// canonical, if set, is the server without entrypoint sugar.
	// Workspace main proxies flatten a module's methods onto the Query root
	// as syntactic convenience; the canonical server preserves the real
	// namespace where constructors and core fields live unshadowed.
	//
	// Load, LoadType, and callers that need to bypass proxies (proxy
	// resolvers, SDK plumbing) use Canonical() to reach it.
	canonical *Server

	// nodeLoader, if set, is called by the node(id:) resolver to load
	// an object from its ID. This allows the Dagger core layer to
	// resolve IDs through a server that has all necessary module
	// dependencies installed, rather than being limited to the
	// current server's schema.
	nodeLoader func(ctx context.Context, id *call.ID) (AnyObjectResult, error)

	// resultServerForCall, if set, rebuilds a dependency-aware server from a
	// result's call graph so the cache can resolve an object class that is not
	// installed in the current server's schema. Reconstruction normally uses
	// the class captured on the shared result at construction time
	// (sharedResult.objClass) while that class's server is alive; this hook
	// is the fallback once that server is gone or when capture missed the
	// path (e.g., persisted-envelope decode, or imports loaded by ID before
	// any class-bearing wrap). Resolved classes are cached back onto the
	// shared so subsequent reconstructions skip the hook. Cold recipe loads
	// also use this hook to select the defining module's schema before dispatch.
	resultServerForCall func(ctx context.Context, resultCall *ResultCall) (*Server, error)
}

func (s *Server) Canonical() *Server {
	if s.canonical != nil {
		return s.canonical
	}
	return s
}

func (s *Server) SetCanonical(canonical *Server) {
	s.canonical = canonical
}

// SetNodeLoader sets a custom loader for the node(id:) resolver.
// This allows the Dagger core layer to resolve IDs through a server
// that has all necessary module dependencies installed.
func (s *Server) SetNodeLoader(loader func(ctx context.Context, id *call.ID) (AnyObjectResult, error)) {
	s.nodeLoader = loader
}

// SetResultServerForCall installs the resolver used for module-defined recipe
// calls and when cache reconstruction or persisted-envelope decoding encounters
// an object type the current server's schema does not have installed. See the
// field doc on Server.resultServerForCall for the full role.
func (s *Server) SetResultServerForCall(loader func(ctx context.Context, resultCall *ResultCall) (*Server, error)) {
	s.resultServerForCall = loader
}

type InstallHook interface {
	InstallObject(ObjectType, ...*ast.Directive)
	InstallInterface(*Interface, ...*ast.Directive)
	// FIXME: add support for other install functions
}

// InstallHookForker is implemented by install hooks that carry server-specific
// state and must be rebound when a server is forked.
type InstallHookForker interface {
	ForkInstallHook(*Server) InstallHook
}

// AroundFunc is a function that is called around every non-cached selection.
//
// It's a little funny looking. I may have goofed it. This will be cleaned up
// soon.
type AroundFunc func(
	context.Context,
	*CallRequest,
) (context.Context, func(res AnyResult, cached bool, err *error))

// TypeDef is a type whose sole practical purpose is to define a GraphQL type,
// so it explicitly includes the Definitive interface.
type TypeDef interface {
	Type
	Definitive
}

// NewServer returns a new Server with the given root object.
func NewServer[T Typed](_ context.Context, root T) (*Server, error) {
	srv := newBlankServer()
	rootClass := NewClass(srv, ClassOpts[T]{})
	rootRes := ObjectResult[T]{
		Result: newDetachedResult(nil, root),
		class:  rootClass,
	}
	srv.root = rootRes

	// Install core interfaces before any objects so that InstallObject
	// can infer implementations for qualifying classes.
	nodeIface := NewInterface("Node", "An object with a globally unique ID.")
	nodeIface.AddField(InterfaceFieldSpec{
		FieldSpec: FieldSpec{
			Name: "id",
			Type: AnyID{},
		},
	})
	srv.interfaces[nodeIface.TypeName()] = nodeIface

	srv.InstallObject(rootClass)
	for _, scalar := range coreScalars {
		srv.InstallScalar(scalar)
	}
	for _, directive := range coreDirectives {
		srv.InstallDirective(directive)
	}

	// Install the node(id: ID!): Node field on the root query.
	srv.Root().ObjectType().Extend(
		FieldSpec{
			Name:        "node",
			Description: "Load any object by its ID.",
			Type: &interfaceTyped{
				name:    "Node",
				nonNull: false,
			},
			Args: NewInputSpecs(
				InputSpec{
					Name: "id",
					Type: AnyID{},
				},
			),
			DoNotCache: "There's no point caching the loading call of an ID vs. letting the ID's calls cache on their own.",
			// the result is the one the ID names
			ReadMetadata: ReadMetadata{HandleIdentity: true},
		},
		func(ctx context.Context, _ AnyResult, args map[string]Input) (AnyResult, error) {
			idable, ok := args["id"].(IDable)
			if !ok {
				return nil, fmt.Errorf("expected IDable, got %T", args["id"])
			}
			id, err := idable.ID()
			if err != nil {
				return nil, fmt.Errorf("expected valid ID: %w", err)
			}
			loaderSrv := CurrentDagqlServer(ctx)
			if loaderSrv == nil {
				loaderSrv = srv
			}
			if loaderSrv.nodeLoader != nil {
				return loaderSrv.nodeLoader(ctx, id)
			}
			return loaderSrv.Load(ctx, id)
		},
	)

	return srv, nil
}

func newBlankServer() *Server {
	srv := &Server{
		objects:        map[string]ObjectType{},
		interfaces:     map[string]*Interface{},
		scalars:        map[string]ScalarType{},
		scalarFilters:  map[string]ViewFilter{},
		typeDefs:       map[string]TypeDef{},
		typeDefFilters: map[string]ViewFilter{},
		directives:     map[string]DirectiveSpec{},
		installLock:    &sync.RWMutex{},
		schemaASTCache: &SchemaASTCache{},
		schemaLock:     &sync.Mutex{},
		handlerOnce:    &sync.Once{},
	}
	srv.self = weak.Make(srv)
	return srv
}

// Fork returns a new server that starts with a clone of the current server's
// installed schema state but with an independent root object and independently
// mutable object type tables.
func (s *Server) Fork(_ context.Context, root Typed) (*Server, error) {
	out := newBlankServer()
	out.telemetry = s.telemetry
	out.View = s.View
	out.canonical = s.canonical
	out.nodeLoader = s.nodeLoader
	out.resultServerForCall = s.resultServerForCall

	s.installLock.RLock()
	defer s.installLock.RUnlock()

	for name, iface := range s.interfaces {
		out.interfaces[name] = iface
	}
	for name, scalar := range s.scalars {
		out.scalars[name] = scalar
	}
	for name, filter := range s.scalarFilters {
		out.scalarFilters[name] = filter
	}
	for name, typeDef := range s.typeDefs {
		out.typeDefs[name] = typeDef
	}
	for name, filter := range s.typeDefFilters {
		out.typeDefFilters[name] = filter
	}
	for name, directive := range s.directives {
		out.directives[name] = directive
	}
	for name, objectType := range s.objects {
		forkable, ok := objectType.(ForkableObjectType)
		if !ok {
			return nil, fmt.Errorf("object type %q (%T) cannot be forked", name, objectType)
		}
		forkedType, err := forkable.ForkObjectType(out)
		if err != nil {
			return nil, fmt.Errorf("fork object type %q: %w", name, err)
		}
		out.objects[name] = forkedType
	}
	for _, hook := range s.installHooks {
		forkable, ok := hook.(InstallHookForker)
		if !ok {
			return nil, fmt.Errorf("install hook %T cannot be forked", hook)
		}
		out.installHooks = append(out.installHooks, forkable.ForkInstallHook(out))
	}

	rootType, ok := out.objects[root.Type().Name()]
	if !ok {
		return nil, fmt.Errorf("forked root type %q not found", root.Type().Name())
	}
	rootObj, err := rootType.New(newDetachedResult(nil, root))
	if err != nil {
		return nil, fmt.Errorf("new forked root: %w", err)
	}
	out.root = rootObj

	// Forked object types are fresh instances, so reconcile their interface
	// implementations on first read rather than assuming the fork carried them.
	out.interfacesDirty = true

	return out, nil
}

// interfaceTyped is a Typed marker that returns an interface type name.
type interfaceTyped struct {
	name    string
	nonNull bool
}

func (m *interfaceTyped) Type() *ast.Type {
	return &ast.Type{
		NamedType: m.name,
		NonNull:   m.nonNull,
	}
}

func (s *Server) invalidateSchemaCache() {
	s.schemaLock.Lock()
	// Another equivalent server may still use the previous immutable AST.
	s.schemaASTCache = &SchemaASTCache{}
	s.schemaLock.Unlock()
}

// Handler returns the handler that serves this server's schema over HTTP,
// built on first use: building one for every request would set up gqlgen's
// transports, extensions and caches again each time.
func (s *Server) Handler() *handler.Server {
	s.handlerOnce.Do(func() {
		s.handler = NewDefaultHandler(s)
	})
	return s.handler
}

// NewDefaultHandler returns a handler that serves es over HTTP. It's
// gqlgen's default server without its cache of parsed queries: query texts
// rarely repeat, since clients write their arguments, IDs included, into them.
func NewDefaultHandler(es graphql.ExecutableSchema) *handler.Server {
	srv := handler.New(es)
	srv.AddTransport(transport.Websocket{
		KeepAlivePingInterval: 10 * time.Second,
	})
	srv.AddTransport(transport.Options{})
	srv.AddTransport(transport.GET{})
	srv.AddTransport(transport.POST{})
	srv.AddTransport(transport.MultipartForm{})
	srv.Use(extension.Introspection{})
	srv.Use(extension.AutomaticPersistedQuery{
		Cache: lru.New[string](100),
	})
	srv.AroundResponses(stampResponse)

	srv.SetValidationRulesFn(func() *rules.Rules {
		validationRules := rules.NewDefaultRules()

		// HACK: these rules are disabled because some clients don't send the right
		// types:
		//   - PHP + Elixir SDKs send enums quoted
		//   - The shell sends enums quoted, and ints/floats as strings
		//   - etc
		validationRules.RemoveRule(rules.ValuesOfCorrectTypeRule.Name)
		validationRules.RemoveRule(rules.ValuesOfCorrectTypeRuleWithoutSuggestions.Name)

		// HACK: this rule is disabled because PHP modules <=v0.15.2 query
		// inputArgs incorrectly.
		//
		// It is replaced with a no-op rather than removed: gqlgen adds
		// ScalarLeafs back after this function whenever no rule has its name.
		validationRules.ReplaceRule(rules.ScalarLeafsRule.Name, func(*validatorcore.Events, validatorcore.AddErrFunc) {})

		// Replace PossibleFragmentSpreads with a version that handles
		// interface-implements-interface per the GraphQL spec.  The
		// default rule only checks possibleTypes overlap, which fails
		// when an interface has no concrete implementors in the current
		// schema view (e.g. `... on TestCustomIface` inside `node(id:)`
		// when the concrete types are in other modules).  Per the spec,
		// `... on A` is valid in a `B` context when A implements B.
		validationRules.ReplaceRule(rules.PossibleFragmentSpreadsRule.Name, possibleFragmentSpreadsRule)

		return validationRules
	})

	return srv
}

var coreScalars = []ScalarType{
	Boolean(false),
	Int(0),
	Float(0),
	String(""),
	AnyID{},
}

// ReevaluateDirective declares @reevaluate. A schema may install it with a
// ViewFilter: in views that hide it, its uses on fields are hidden too (see
// SchemaForView).
var ReevaluateDirective = DirectiveSpec{
	Name: "reevaluate",
	Description: FormatDescription(
		`Indicates that every evaluation of this field may give a new result or
		repeat a side effect. A client must evaluate it again for each use: it
		must not reuse an ID it fetched for an object built through this field.`),
	Args: NewInputSpecs(
		InputSpec{
			Name: "when",
			Description: FormatDescription(
				`Only calls that set one of these Boolean arguments to true are
				reevaluated. When omitted, every call is.`),
			Type: Optional[ArrayInput[String]]{},
		},
	),
	Locations: []DirectiveLocation{
		DirectiveLocationFieldDefinition,
	},
}

var coreDirectives = []DirectiveSpec{
	{
		Name: "deprecated",
		Description: FormatDescription(
			`The @deprecated built-in directive is used within the type system
			definition language to indicate deprecated portions of a GraphQL
			service's schema, such as deprecated fields on a type, arguments on a
			field, input fields on an input type, or values of an enum type.`),
		Args: NewInputSpecs(
			InputSpec{
				Name: "reason",
				Description: FormatDescription(
					`Explains why this element was deprecated, usually also including a
					suggestion for how to access supported similar data. Formatted in
					[Markdown](https://daringfireball.net/projects/markdown/).`),
				Type:    String(""),
				Default: String("No longer supported"),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationFieldDefinition,
			DirectiveLocationArgumentDefinition,
			DirectiveLocationInputFieldDefinition,
			DirectiveLocationEnumValue,
		},
	},
	{
		Name: "experimental",
		Description: FormatDescription(
			`Explains why this element is marked experimental.
			Formatted in [Markdown](https://daringfireball.net/projects/markdown/).`),
		Args: NewInputSpecs(
			InputSpec{
				Name:        "reason",
				Description: FormatDescription(`Explains why this element was marked experimental.`),
				Type:        String(""),
				Default:     String("Not stabilized"),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationFieldDefinition,
			DirectiveLocationArgumentDefinition,
			DirectiveLocationInputFieldDefinition,
			DirectiveLocationEnumValue,
		},
	},
	ReevaluateDirective,
	{
		Name:        "sourceMap",
		Description: FormatDescription(`Indicates the source information for where a given field is defined.`),
		Args: NewInputSpecs(
			InputSpec{
				Name: "module",
				Type: String(""),
			},
			InputSpec{
				Name: "filename",
				Type: String(""),
			},
			InputSpec{
				Name: "line",
				Type: Int(0),
			},
			InputSpec{
				Name: "column",
				Type: Int(0),
			},
			InputSpec{
				Name: "url",
				Type: String(""),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationScalar,
			DirectiveLocationObject,
			DirectiveLocationFieldDefinition,
			DirectiveLocationArgumentDefinition,
			DirectiveLocationUnion,
			DirectiveLocationEnum,
			DirectiveLocationEnumValue,
			DirectiveLocationInputObject,
		},
	},
	{
		Name:        "enumValue",
		Description: FormatDescription(`Indicates the underlying value of an enum member.`),
		Args: NewInputSpecs(
			InputSpec{
				Name: "value",
				Type: String(""),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationEnumValue,
		},
	},
	{
		Name:        "defaultPath",
		Description: FormatDescription(`Indicates that the argument defaults to a contextual path.`),
		Args: NewInputSpecs(
			InputSpec{
				Name: "path",
				Type: String(""),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationArgumentDefinition,
		},
	},
	{
		Name:        "defaultAddress",
		Description: FormatDescription(`Indicates that the argument defaults to a container address.`),
		Args: NewInputSpecs(
			InputSpec{
				Name: "address",
				Type: String(""),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationArgumentDefinition,
		},
	},
	{
		Name:        "ignorePatterns",
		Description: FormatDescription(`Filter directory contents using .gitignore-style glob patterns.`),
		Args: NewInputSpecs(
			InputSpec{
				Name: "patterns",
				Type: ArrayInput[String](nil),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationArgumentDefinition,
		},
	},
	{
		Name:        "expectedType",
		Description: FormatDescription(`Indicates the expected object or interface type for an ID value. On arguments, indicates what type of ID is expected. On fields, indicates the type of the returned ID.`),
		Args: NewInputSpecs(
			InputSpec{
				Name:        "name",
				Description: FormatDescription(`The name of the expected type.`),
				Type:        String(""),
			},
		),
		Locations: []DirectiveLocation{
			DirectiveLocationArgumentDefinition,
			DirectiveLocationFieldDefinition,
		},
	},
	{
		Name:        "check",
		Description: FormatDescription(`Indicates that this function is a check.`),
		Args:        NewInputSpecs(), // none
		Locations: []DirectiveLocation{
			DirectiveLocationFieldDefinition,
		},
	},
	{
		Name:        "generate",
		Description: FormatDescription(`Indicates that this function is a generate function.`),
		Args:        NewInputSpecs(), // none
		Locations: []DirectiveLocation{
			DirectiveLocationFieldDefinition,
		},
	},
}

// Root returns the root object of the server. It is suitable for passing to
// Resolve to resolve a query.
func (s *Server) Root() AnyObjectResult {
	return s.root
}

// InstallObject installs the given Object type into the schema, or returns the
// previously installed type if it was already present
func (s *Server) InstallObject(class ObjectType, directives ...*ast.Directive) ObjectType {
	s.installLock.Lock()

	if class, ok := s.objects[class.TypeName()]; ok {
		s.installLock.Unlock()
		return class
	}

	s.invalidateSchemaCache()

	s.objects[class.TypeName()] = class
	s.interfacesDirty = true
	s.installLock.Unlock()

	for _, hook := range s.installHooks {
		hook.InstallObject(class, directives...)
	}

	return class
}

// markInterfacesDirty flags interface inference as stale, so it re-runs on the
// next read of the type system (see reconcileInterfaceImplsIfDirty). Install
// flows that add fields to a class after InstallObject -- e.g. a sync field
// added via Fields.Install -- call this so the completed class is re-checked;
// InstallObject's own flag may already have been consumed by an intervening
// read (such as an install hook). It must not be called while holding a class's
// field lock: it takes installLock, and reconciliation takes installLock before
// reading field specs.
func (s *Server) markInterfacesDirty() {
	s.installLock.Lock()
	defer s.installLock.Unlock()
	s.interfacesDirty = true
}

// InstallInterface installs the given Interface type into the schema.
// If an interface with the same name is already installed, it is returned.
func (s *Server) InstallInterface(iface *Interface, directives ...*ast.Directive) *Interface {
	s.installLock.Lock()
	if len(directives) > 0 {
		iface.addDirectives(directives...)
	}
	installed := s.installInterfaceLocked(iface)
	s.installLock.Unlock()

	for _, hook := range s.installHooks {
		hook.InstallInterface(installed, directives...)
	}

	return installed
}

// installInterfaceLocked is the lock-held implementation of InstallInterface.
func (s *Server) installInterfaceLocked(iface *Interface) *Interface {
	if existing, ok := s.interfaces[iface.TypeName()]; ok {
		return existing
	}
	s.interfaces[iface.TypeName()] = iface
	s.interfacesDirty = true
	s.invalidateSchemaCache()
	return iface
}

// interfaceRelationSet records "type implements interface" pairs, keyed by type
// name then interface name.
type interfaceRelationSet map[string]map[string]struct{}

func (rels interfaceRelationSet) add(typeName, ifaceName string) {
	if rels[typeName] == nil {
		rels[typeName] = map[string]struct{}{}
	}
	rels[typeName][ifaceName] = struct{}{}
}

func (rels interfaceRelationSet) has(typeName, ifaceName string) bool {
	if rels[typeName] == nil {
		return false
	}
	_, ok := rels[typeName][ifaceName]
	return ok
}

func (rels interfaceRelationSet) del(typeName, ifaceName string) bool {
	if rels[typeName] == nil {
		return false
	}
	if _, ok := rels[typeName][ifaceName]; !ok {
		return false
	}
	delete(rels[typeName], ifaceName)
	return true
}

// reconcileInterfaceImplsIfDirty reconciles interface implementations if an
// install has invalidated them since the last reconcile, then clears the flag.
// Read paths into the type system (SchemaForView, ObjectType, InterfaceType)
// call this so reconciliation happens once, lazily, against the fully-installed
// schema -- recovering the cost of the single post-pass this replaced while
// keeping InstallInterface retroactive. The common case (not dirty) only takes
// the read lock, so it stays cheap on the hot query-resolution path.
func (s *Server) reconcileInterfaceImplsIfDirty() {
	s.installLock.RLock()
	dirty := s.interfacesDirty
	s.installLock.RUnlock()
	if !dirty {
		return
	}

	s.installLock.Lock()
	defer s.installLock.Unlock()
	if s.interfacesDirty {
		s.interfacesDirty = false
		s.reconcileInterfaceImplsLocked(s.View)
	}
}

// reconcileInterfaceImplsLocked recomputes which objects and interfaces
// structurally implement each installed interface and records the results on
// the types themselves. It considers every installed object and interface, so
// an interface is matched against types installed both before and after it;
// this is what makes InstallInterface retroactive.
//
// The caller must hold s.installLock.
func (s *Server) reconcileInterfaceImplsLocked(view call.View) {
	if len(s.interfaces) == 0 {
		return
	}

	rels := interfaceRelationSet{}
	permanent := interfaceRelationSet{}

	// Seed every (object, interface) and (interface, interface) pair as a
	// candidate, then whittle the set down in the loop below. Assuming all
	// pairs hold and only removing the disproven ones computes a greatest
	// fixed point, which is what lets mutually recursive, covariant
	// relationships resolve: e.g. `Obj.self: Obj` satisfies `Iface.self: Iface`
	// only if Obj implements Iface, which is the very pair we're proving.
	sortutil.RangeSorted(s.objects, func(objName string, obj ObjectType) {
		if _, ok := obj.(InterfaceImplementor); !ok {
			return
		}
		sortutil.RangeSorted(s.interfaces, func(ifaceName string, _ *Interface) {
			rels.add(objName, ifaceName)
		})
	})
	sortutil.RangeSorted(s.interfaces, func(typeName string, _ *Interface) {
		sortutil.RangeSorted(s.interfaces, func(ifaceName string, _ *Interface) {
			if typeName != ifaceName {
				rels.add(typeName, ifaceName)
			}
		})
	})

	// Relationships that were declared explicitly (or inferred by an earlier
	// pass) are facts, not candidates: keep them in permanent so the loop
	// never disproves them, and add them to rels so they count as evidence
	// when checking other pairs.
	sortutil.RangeSorted(s.objects, func(objName string, obj ObjectType) {
		withInterfaces, ok := obj.(objectTypeWithInterfaces)
		if !ok {
			return
		}
		for _, iface := range withInterfaces.Interfaces() {
			if iface == nil {
				continue
			}
			if _, ok := s.interfaces[iface.TypeName()]; !ok {
				continue
			}
			rels.add(objName, iface.TypeName())
			permanent.add(objName, iface.TypeName())
		}
	})
	sortutil.RangeSorted(s.interfaces, func(typeName string, iface *Interface) {
		for ifaceName := range iface.Interfaces() {
			if _, ok := s.interfaces[ifaceName]; !ok {
				continue
			}
			rels.add(typeName, ifaceName)
			permanent.add(typeName, ifaceName)
		}
	})

	// Drop any candidate pair whose fields don't structurally line up, using
	// the shrinking rels set as the oracle for nested type comparisons.
	// Removing one pair can invalidate another, so iterate until stable.
	changed := true
	for changed {
		changed = false
		checker := func(typeName, ifaceName string) bool {
			return rels.has(typeName, ifaceName)
		}

		sortutil.RangeSorted(s.objects, func(objName string, obj ObjectType) {
			sortutil.RangeSorted(s.interfaces, func(ifaceName string, iface *Interface) {
				if !rels.has(objName, ifaceName) || permanent.has(objName, ifaceName) {
					return
				}
				if !iface.Satisfies(obj, view, checker) {
					changed = rels.del(objName, ifaceName) || changed
				}
			})
		})

		sortutil.RangeSorted(s.interfaces, func(typeName string, typ *Interface) {
			sortutil.RangeSorted(s.interfaces, func(ifaceName string, iface *Interface) {
				if typeName == ifaceName || !rels.has(typeName, ifaceName) || permanent.has(typeName, ifaceName) {
					return
				}
				if !iface.SatisfiedByInterface(typ, view, checker) {
					changed = rels.del(typeName, ifaceName) || changed
				}
			})
		})
	}

	// The surviving pairs are the proven relationships; record them on the
	// types, skipping any already declared.
	sortutil.RangeSorted(s.objects, func(objName string, obj ObjectType) {
		impl, ok := obj.(InterfaceImplementor)
		if !ok {
			return
		}
		sortutil.RangeSorted(s.interfaces, func(ifaceName string, iface *Interface) {
			if !rels.has(objName, ifaceName) || objectTypeHasInterface(obj, ifaceName) {
				return
			}
			impl.ImplementInterfaceUnchecked(iface)
		})
	})

	sortutil.RangeSorted(s.interfaces, func(typeName string, typ *Interface) {
		sortutil.RangeSorted(s.interfaces, func(ifaceName string, iface *Interface) {
			if typeName == ifaceName || !rels.has(typeName, ifaceName) {
				return
			}
			if _, ok := typ.Interfaces()[ifaceName]; ok {
				return
			}
			if interfaceImplementsTransitive(iface, typeName, nil) {
				return
			}
			typ.ImplementInterface(iface)
			s.invalidateSchemaCache()
		})
	})
}

// objectTypeHasInterface reports whether obj already declares the named
// interface.
func objectTypeHasInterface(obj ObjectType, ifaceName string) bool {
	withInterfaces, ok := obj.(objectTypeWithInterfaces)
	if !ok {
		return false
	}
	for _, iface := range withInterfaces.Interfaces() {
		if iface != nil && iface.TypeName() == ifaceName {
			return true
		}
	}
	return false
}

// interfaceImplementsTransitive reports whether iface implements target either
// directly or through another interface it implements. It guards against
// re-declaring an existing (possibly indirect) relationship and against cycles.
func interfaceImplementsTransitive(iface *Interface, target string, seen map[string]struct{}) bool {
	if iface == nil {
		return false
	}
	if iface.TypeName() == target {
		return true
	}
	if seen == nil {
		seen = map[string]struct{}{}
	}
	if _, ok := seen[iface.TypeName()]; ok {
		return false
	}
	seen[iface.TypeName()] = struct{}{}
	for _, implemented := range iface.Interfaces() {
		if interfaceImplementsTransitive(implemented, target, seen) {
			return true
		}
	}
	return false
}

// InterfaceType returns the Interface with the given name, if it exists.
func (s *Server) InterfaceType(name string) (*Interface, bool) {
	s.reconcileInterfaceImplsIfDirty()
	s.installLock.RLock()
	defer s.installLock.RUnlock()
	t, ok := s.interfaces[name]
	return t, ok
}

// InstallScalar installs the given Scalar type into the schema, or returns the
// previously installed type if it was already present.
//
// If a ViewFilter is supplied, the scalar is only emitted in the schema for
// views that match the filter. The scalar is always available for input
// decoding, regardless of view — this lets a field with version-specific visibility accept the
// scalar as an argument value at runtime.
func (s *Server) InstallScalar(scalar ScalarType, filter ...ViewFilter) ScalarType {
	s.installLock.Lock()
	defer s.installLock.Unlock()
	if scalar, ok := s.scalars[scalar.TypeName()]; ok {
		return scalar
	}
	s.invalidateSchemaCache()
	s.scalars[scalar.TypeName()] = scalar
	if len(filter) > 0 && filter[0] != nil {
		s.scalarFilters[scalar.TypeName()] = filter[0]
	}
	return scalar
}

// InstallDirective installs the given Directive type into the schema.
func (s *Server) InstallDirective(directive DirectiveSpec) {
	s.installLock.Lock()
	defer s.installLock.Unlock()
	s.directives[directive.Name] = directive
	s.invalidateSchemaCache()
}

// InstallTypeDef installs an arbitrary type definition into the schema.
func (s *Server) InstallTypeDef(def TypeDef, filter ...ViewFilter) {
	s.installLock.Lock()
	defer s.installLock.Unlock()
	s.typeDefs[def.TypeName()] = def
	if len(filter) > 0 && filter[0] != nil {
		s.typeDefFilters[def.TypeName()] = filter[0]
	}
	s.invalidateSchemaCache()
}

// ObjectType returns the ObjectType with the given name, if it exists.
func (s *Server) ObjectType(name string) (ObjectType, bool) {
	s.reconcileInterfaceImplsIfDirty()
	s.installLock.RLock()
	defer s.installLock.RUnlock()
	t, ok := s.objects[name]
	return t, ok
}

// ScalarType returns the ScalarType with the given name, if it exists.
func (s *Server) ScalarType(name string) (ScalarType, bool) {
	s.installLock.RLock()
	defer s.installLock.RUnlock()
	t, ok := s.scalars[name]
	return t, ok
}

// InputType returns the InputType with the given name, if it exists.
func (s *Server) TypeDef(name string) (TypeDef, bool) {
	s.installLock.RLock()
	defer s.installLock.RUnlock()
	t, ok := s.typeDefs[name]
	return t, ok
}

// Around installs a function to be called around every non-cached selection.
func (s *Server) Around(rec AroundFunc) {
	s.telemetry = rec
}

// Query is a convenience method for executing a query against the server
// without having to go through HTTP. This can be useful for introspection, for
// example.
func (s *Server) Query(ctx context.Context, query string, vars map[string]any) (map[string]any, error) {
	ctx = srvToContext(ctx, s)
	return s.ExecOp(ctx, &graphql.OperationContext{
		RawQuery:  query,
		Variables: vars,
	})
}

var _ graphql.ExecutableSchema = (*Server)(nil)

// Schema returns the current schema of the server.
func (s *Server) Schema() *ast.Schema {
	return s.SchemaForView(s.View)
}

func (s *Server) SchemaForView(view call.View) *ast.Schema {
	return s.schemaASTForView(view).schema
}

func (s *Server) schemaASTForView(view call.View) *schemaASTEntry {
	s.reconcileInterfaceImplsIfDirty()
	s.installLock.RLock()
	defer s.installLock.RUnlock()
	s.schemaLock.Lock()
	defer s.schemaLock.Unlock()
	return s.schemaASTCache.get(view, s.buildSchemaAST)
}

// buildSchemaAST reads metadata while installLock is held. The result carries
// no server-specific execution state and is immutable after publication.
func (s *Server) buildSchemaAST(view call.View) (*ast.Schema, digest.Digest) {
	queryType := s.Root().Type().Name()
	schema := &ast.Schema{
		Types:         make(map[string]*ast.Definition),
		PossibleTypes: make(map[string][]*ast.Definition),
	}
	sortutil.RangeSorted(s.objects, func(_ string, t ObjectType) {
		if !typeVisibleInView(t, view) {
			return
		}
		def := definition(ast.Object, t, view)
		if def.Name == queryType {
			schema.Query = def
		}
		schema.AddTypes(def)
		schema.AddPossibleType(def.Name, def)

		// Also register this object as a possible type for each interface it
		// declares via def.Interfaces.
		for _, ifaceName := range def.Interfaces {
			schema.AddPossibleType(ifaceName, def)
		}
	})
	// Emit interface definitions.
	sortutil.RangeSorted(s.interfaces, func(_ string, iface *Interface) {
		if !typeVisibleInView(iface, view) {
			return
		}
		def := iface.Definition(view)
		schema.AddTypes(def)
	})
	sortutil.RangeSorted(s.scalars, func(name string, t ScalarType) {
		if filter, ok := s.scalarFilters[name]; ok && !filter.Contains(view) {
			return
		}
		def := definition(ast.Scalar, t, view)
		schema.AddTypes(def)
		schema.AddPossibleType(def.Name, def)
	})
	sortutil.RangeSorted(s.typeDefs, func(name string, t TypeDef) {
		if !typeVisibleInView(t, view) {
			return
		}
		if filter, ok := s.typeDefFilters[name]; ok && !filter.Contains(view) {
			return
		}
		def := t.TypeDefinition(view)
		schema.AddTypes(def)
		schema.AddPossibleType(def.Name, def)
	})
	schema.Directives = map[string]*ast.DirectiveDefinition{}
	hiddenDirectives := map[string]bool{}
	sortutil.RangeSorted(s.directives, func(n string, d DirectiveSpec) {
		if d.ViewFilter != nil && !d.ViewFilter.Contains(view) {
			hiddenDirectives[n] = true
			return
		}
		schema.Directives[n] = d.DirectiveDefinition(view)
	})
	// A directive hidden in this view must not be used in it either.
	if len(hiddenDirectives) > 0 {
		for _, def := range schema.Types {
			def.Directives = withoutDirectives(def.Directives, hiddenDirectives)
			for _, field := range def.Fields {
				field.Directives = withoutDirectives(field.Directives, hiddenDirectives)
				for _, arg := range field.Arguments {
					arg.Directives = withoutDirectives(arg.Directives, hiddenDirectives)
				}
			}
		}
	}
	return schema, schemaDigest(schema)
}

// withoutDirectives returns dirs without the directives named in hidden.
func withoutDirectives(dirs ast.DirectiveList, hidden map[string]bool) ast.DirectiveList {
	if !slices.ContainsFunc(dirs, func(d *ast.Directive) bool { return hidden[d.Name] }) {
		return dirs
	}
	return slices.DeleteFunc(slices.Clone(dirs), func(d *ast.Directive) bool { return hidden[d.Name] })
}

type viewFilteredType interface {
	ViewFilter() ViewFilter
}

func viewFilterForType(t Type) ViewFilter {
	if viewFiltered, ok := t.(viewFilteredType); ok {
		return viewFiltered.ViewFilter()
	}
	return nil
}

func typeVisibleInView(t Type, view call.View) bool {
	viewFilter := viewFilterForType(t)
	return viewFilter == nil || viewFilter.Contains(view)
}

// SchemaDigest returns the digest of the current schema.
func (s *Server) SchemaDigest() digest.Digest {
	return s.schemaASTForView(s.View).digest
}

// Complexity returns the complexity of the given field.
func (s *Server) Complexity(ctx context.Context, typeName, field string, childComplexity int, args map[string]any) (int, bool) {
	// TODO
	return 1, false
}

// ExtendedError is an error that can provide extra data in an error response.
type ExtendedError interface {
	error
	Extensions() map[string]any
}

// Exec implements graphql.ExecutableSchema.
func (s *Server) Exec(ctx1 context.Context) graphql.ResponseHandler {
	return func(ctx context.Context) (res *graphql.Response) {
		gqlOp := graphql.GetOperationContext(ctx)
		// gqlgen read, parsed and validated the request before this handler
		RecordStep(ctx, "graphql.read", gqlOp.Stats.Read.Start, gqlOp.Stats.Read.End)
		RecordStep(ctx, "graphql.parse", gqlOp.Stats.Parsing.Start, gqlOp.Stats.Parsing.End)
		RecordStep(ctx, "graphql.validate", gqlOp.Stats.Validation.Start, gqlOp.Stats.Validation.End)

		if err := gqlOp.Validate(ctx); err != nil {
			return graphql.ErrorResponse(ctx, "validate: %s", err)
		}

		results, err := s.ExecOp(ctx, gqlOp)
		if err != nil {
			return &graphql.Response{
				Errors: gqlErrs(err),
			}
		}

		_, marshalStep := BeginStep(ctx, "graphql.marshal")
		data, err := json.Marshal(results)
		marshalStep.End(err)
		if err != nil {
			return graphql.ErrorResponse(ctx, "marshal: %s", err)
		}

		return &graphql.Response{
			Data: json.RawMessage(data),
		}
	}
}

func gqlErrs(err error) (errs gqlerror.List) {
	if list, ok := err.(gqlerror.List); ok {
		return list
	}
	if unwrap, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range unwrap.Unwrap() {
			errs = append(errs, gqlErrs(e)...)
		}
	} else if err != nil {
		errs = append(errs, gqlErr(err, nil))
	}
	return
}

func (s *Server) ExecOp(ctx context.Context, gqlOp *graphql.OperationContext) (results map[string]any, rerr error) {
	ctx = srvToContext(ctx, s)
	if gqlOp.Doc == nil {
		gqlOp.Doc, rerr = parser.ParseQuery(&ast.Source{Input: gqlOp.RawQuery})
		if rerr != nil {
			return nil, gqlErrs(rerr)
		}

		// nolintlint is included because staticcheck's verdict on this line
		// differs between environments (stale/partial staticcheck results make
		// nolintlint report the directive as unused in CI while local runs
		// need it), so the bare directive flaps.
		//nolint:staticcheck,nolintlint // annoying, but we can't easily switch to this without inconsistencies
		listErr := validator.Validate(s.Schema(), gqlOp.Doc)
		if len(listErr) != 0 {
			for _, e := range listErr {
				errcode.Set(e, errcode.ValidationFailed)
			}
			return nil, listErr
		}
	}
	results = make(map[string]any)
	for _, op := range gqlOp.Doc.Operations {
		switch op.Operation {
		case ast.Query:
			if gqlOp.OperationName != "" && gqlOp.OperationName != op.Name {
				continue
			}
			var sels []Selection
			selCtx, selStep := BeginStep(ctx, "graphql.selections")
			sels, rerr = s.parseASTSelections(selCtx, gqlOp, s.root.Type(), op.SelectionSet)
			selStep.End(rerr)
			if rerr != nil {
				return nil, fmt.Errorf("query:\n%s\n\nerror: parse selections: %w", gqlOp.RawQuery, rerr)
			}
			resolveCtx, resolveStep := BeginStep(ctx, "graphql.resolve")
			results, rerr = s.Resolve(resolveCtx, s.root, sels...)
			resolveStep.End(rerr)
			if rerr != nil {
				return nil, rerr
			}
		case ast.Mutation:
			// TODO
			return nil, fmt.Errorf("mutations not supported")
		case ast.Subscription:
			// TODO
			return nil, fmt.Errorf("subscriptions not supported")
		}
	}
	return results, nil
}

// maxConcurrentResolvers bounds parallel resolution within a single pool.
// Each level of a query gets its own pool, so this caps fan-out width per
// node (e.g. one goroutine per list element or sibling selection), not the
// total goroutine count for a request. Without a bound, a single query
// selecting into a large list can spawn tens of thousands of goroutines at
// once, overwhelming downstream resources (telemetry, syscalls, memory).
const maxConcurrentResolvers = 100

// Resolve resolves the given selections on the given object.
//
// Each selection is resolved in parallel, and the results are returned in a
// map whose keys correspond to the selection's field name or alias.
func (s *Server) Resolve(ctx context.Context, self AnyObjectResult, sels ...Selection) (map[string]any, error) {
	ctx = srvToContext(ctx, s)
	if len(sels) == 0 {
		return nil, nil
	}

	if len(sels) == 1 {
		sel := sels[0]
		if !s.selectionMatches(sel, self.ObjectType()) {
			return map[string]any{}, nil
		}
		// Resolve is in the hot path, so avoiding overhead of goroutines, sync.Map, etc. when there's only
		// one selection (probably the most common case) likely pays off.
		res, err := s.resolvePath(ctx, self, sel)
		if err != nil {
			return nil, gqlErrs(err)
		}
		return map[string]any{sel.Name(): res}, nil
	}

	results := new(sync.Map)

	pool := pool.New().WithErrors().WithMaxGoroutines(maxConcurrentResolvers)
	objectType := self.ObjectType()
	for _, sel := range sels {
		pool.Go(func() error {
			if !s.selectionMatches(sel, objectType) {
				return nil
			}
			res, err := s.resolvePath(ctx, self, sel)
			if err != nil {
				return err
			}
			results.Store(sel.Name(), res)
			return nil
		})
	}
	if err := pool.Wait(); err != nil {
		return nil, gqlErrs(err)
	}

	resultsMap := make(map[string]any)
	results.Range(func(key, value any) bool {
		resultsMap[key.(string)] = value
		return true
	})
	return resultsMap, nil
}

func (s *Server) selectionMatches(sel Selection, objectType ObjectType) bool {
	for _, condition := range sel.TypeConditions {
		if !s.typeConditionMatchesObject(condition, objectType) {
			return false
		}
	}
	return true
}

type objectTypeWithInterfaces interface {
	Interfaces() []*Interface
}

func (s *Server) typeConditionMatchesObject(condition string, objectType ObjectType) bool {
	if objectType == nil {
		return condition == ""
	}
	objectTypeName := objectType.TypeName()
	if s.typeConditionMatches(condition, objectTypeName) {
		return true
	}
	// A node loader can return an object instantiated by a dependency-aware
	// schema. In that case this server may know the fragment interface but not
	// have the loaded object's implementor relationship registered, so check the
	// actual object type structurally before dropping the selection.
	if conditionIface, ok := s.InterfaceType(condition); ok && conditionIface.Satisfies(objectType, s.View) {
		return true
	}
	// If the object type itself carries interface relationships from the schema
	// that instantiated it, honor those too.
	withInterfaces, ok := objectType.(objectTypeWithInterfaces)
	if ok {
		for _, iface := range withInterfaces.Interfaces() {
			if iface == nil {
				continue
			}
			if iface.TypeName() == condition {
				return true
			}
			if _, ok := iface.Interfaces()[condition]; ok {
				return true
			}
		}
	}
	// A dependency object may be loaded from a schema that did not register this
	// server's interface as an implementor relationship, even though the object is
	// compatible enough to evaluate the fragment. Avoid dropping the fragment in
	// that case; actual field resolution will still fail if field signatures aren't
	// usable.
	if conditionIface, ok := s.InterfaceType(condition); ok && interfaceFieldsPresent(conditionIface, objectType, s.View) {
		return true
	}
	return false
}

func interfaceFieldsPresent(iface *Interface, objectType ObjectType, view call.View) bool {
	for _, ifaceField := range iface.FieldSpecs(view) {
		field, ok := objectType.FieldSpec(ifaceField.Name, view)
		if !ok || !idTargetsCompatible(ifaceField.Args, field.Args, view, nil) {
			return false
		}
	}
	return true
}

// ObjectTypeForID resolves the object type named by id without evaluating the
// object itself. A recipe's module provenance is authoritative even when the
// current schema carries another version of the same named type.
func (s *Server) ObjectTypeForID(ctx context.Context, id *call.ID) (ObjectType, bool, error) {
	objType, _, ok, err := s.ObjectTypeAndServerForID(ctx, id)
	return objType, ok, err
}

// ObjectTypeAndServerForID resolves the object type named by id and the server
// whose schema defines it, without evaluating the object itself. The defining
// server matters to callers that must retain the type's schema after switching
// to another schema which may not contain the type.
func (s *Server) ObjectTypeAndServerForID(ctx context.Context, id *call.ID) (ObjectType, *Server, bool, error) {
	if id == nil || id.Type() == nil {
		return nil, nil, false, nil
	}
	typeName := id.Type().NamedType()
	if id.IsHandle() || id.Module() == nil || id.Module().ID() == nil || s.resultServerForCall == nil {
		if objType, ok := s.ObjectType(typeName); ok {
			return objType, s, true, nil
		}
		return nil, nil, false, nil
	}

	// A same-named type in the caller's schema may belong to an older module
	// revision. In particular, rebinding a state-returning tool after reload
	// must not replace its new toolset with that older definition.
	moduleResult, err := s.LoadType(ctx, id.Module().ID())
	if err != nil {
		return nil, nil, false, fmt.Errorf("resolve object type %q module: %w", typeName, err)
	}
	resolved, err := s.serverForRecipeModule(ctx, id, moduleResult)
	if err != nil {
		return nil, nil, false, fmt.Errorf("resolve object type %q schema: %w", typeName, err)
	}
	if resolved == nil {
		return nil, nil, false, nil
	}
	objType, ok := resolved.ObjectType(typeName)
	return objType, resolved, ok, nil
}

// serverForRecipeModule resolves the schema that defined a recipe vertex. The
// module's own dependencies supply its schema; unrelated modules in receiver or
// argument recipes are resolved independently when loading those vertices.
func (s *Server) serverForRecipeModule(ctx context.Context, id *call.ID, moduleResult AnyResult) (*Server, error) {
	if moduleResult == nil {
		return nil, fmt.Errorf("module result is null")
	}
	shared := moduleResult.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return nil, fmt.Errorf("module result is not attached")
	}
	resultCall := &ResultCall{
		Kind:  ResultCallKindField,
		Type:  NewResultCallType(id.Type().ToAST()),
		Field: id.Field(),
		View:  id.View(),
		Module: &ResultCallModule{
			ResultRef: &ResultCallRef{ResultID: uint64(shared.id), shared: shared},
			Name:      id.Module().Name(),
			Ref:       id.Module().Ref(),
			Pin:       id.Module().Pin(),
		},
	}
	return s.resultServerForCall(ctx, resultCall)
}

// Load loads the object with the given ID.
func (s *Server) Load(ctx context.Context, id *call.ID) (AnyObjectResult, error) {
	ctx = srvToContext(ctx, s)
	if id == nil {
		return nil, fmt.Errorf("load: nil ID")
	}
	// Delegate to the canonical server so IDs are always evaluated
	// against the real schema, not the sugared one.
	if c := s.canonical; c != nil {
		return c.Load(ctx, id)
	}
	res, err := s.LoadType(ctx, id)
	if err != nil {
		return nil, err
	}
	object, err := s.toSelectable(ctx, res)
	if err != nil {
		return nil, err
	}
	return scopeObject(ctx, s, object)
}

func (s *Server) loadNthValue(
	ctx context.Context,
	parent AnyResult,
	nth int,
	nullAsError bool,
) (AnyResult, error) {
	if parent == nil {
		if nullAsError {
			return nil, fmt.Errorf("item %d is null from enumerable", nth)
		}
		return nil, nil
	}

	res, err := parent.NthValue(ctx, nth)
	if err != nil {
		return nil, fmt.Errorf("nth %d: %w", nth, err)
	}
	if res == nil {
		if nullAsError {
			return nil, fmt.Errorf("item %d is null from enumerable", nth)
		}
		return nil, nil
	}

	res, ok := res.DerefValue()
	if !ok || res == nil {
		if nullAsError {
			return nil, fmt.Errorf("item %d is null from enumerable", nth)
		}
		return nil, nil
	}
	if _, scoped := UnwrapAs[HasResultScope](res); scoped && CurrentResultScope(ctx) != nil {
		object, err := s.toSelectable(ctx, res)
		if err != nil {
			return nil, err
		}
		return scopeObject(ctx, s, object)
	}
	return res, nil
}

// resolveLeafList renders the elements of a list that are leaves of the query
// (they have no subselections).
func (s *Server) resolveLeafList(ctx context.Context, val AnyResult, enum Enumerable) ([]any, error) {
	if values, ok := enum.(valueEnumerable); ok {
		// read plain values straight from the list (see valueEnumerable)
		results, err := leafValues(values)
		if err != nil {
			return nil, err
		}
		for i, result := range results {
			results[i], err = viewLeaf(result, s.View)
			if err != nil {
				return nil, fmt.Errorf("nth %d: %w", i+1, err)
			}
		}
		return results, nil
	}
	// resolve serially (fast path, no goroutine overhead)
	results := make([]any, enum.Len()) // TODO subtle: favor [] over null result
	for nth := 1; nth <= len(results); nth++ {
		elemVal, err := s.loadNthValue(ctx, val, nth, false)
		if err != nil {
			return nil, err
		}
		if elemVal == nil || elemVal.Unwrap() == nil {
			continue
		}
		results[nth-1], err = viewLeaf(elemVal.Unwrap(), s.View)
		if err != nil {
			return nil, fmt.Errorf("nth %d: %w", nth, err)
		}
	}
	return results, nil
}

// viewLeaf renders a query leaf in the caller's view, including enum values
// nested in typed lists and nullable wrappers. Other scalar values are unchanged.
func viewLeaf(val any, view call.View) (any, error) {
	if result, ok := val.(AnyResult); ok {
		return viewLeaf(result.Unwrap(), view)
	}
	if nullable, ok := val.(Derefable); ok {
		inner, valid := nullable.Deref()
		if !valid || inner == nil {
			return nil, nil
		}
		return viewLeaf(inner, view)
	}
	if values, ok := val.(Enumerable); ok {
		results := make([]any, values.Len())
		for nth := 1; nth <= len(results); nth++ {
			elem, err := values.Nth(nth)
			if err != nil {
				return nil, fmt.Errorf("nth %d: %w", nth, err)
			}
			results[nth-1], err = viewLeaf(elem, view)
			if err != nil {
				return nil, fmt.Errorf("nth %d: %w", nth, err)
			}
		}
		return results, nil
	}
	if viewed, ok := val.(ViewLiteraler); ok {
		return viewed.ViewLiteral(view).ToInput(), nil
	}
	return val, nil
}

func beginLoadTypeCacheOperation(ctx context.Context, id *call.ID) (*Cache, cacheOperation, string, error) {
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, cacheOperation{}, "", fmt.Errorf("load %s: current client metadata: %w", id.Display(), err)
	}
	if clientMetadata.SessionID == "" {
		return nil, cacheOperation{}, "", fmt.Errorf("load %s: empty session ID", id.Display())
	}
	cache, err := EngineCache(ctx)
	if err != nil {
		return nil, cacheOperation{}, "", fmt.Errorf("load %s: current dagql cache: %w", id.Display(), err)
	}
	cacheOp, err := cache.beginSessionOperation(clientMetadata.SessionID)
	if err != nil {
		return nil, cacheOperation{}, "", fmt.Errorf("load %s: %w", id.Display(), err)
	}
	return cache, cacheOp, clientMetadata.SessionID, nil
}

func (s *Server) LoadType(ctx context.Context, id *call.ID) (ret AnyResult, rerr error) {
	ctx = srvToContext(ctx, s)
	if id == nil {
		return nil, fmt.Errorf("load type: nil ID")
	}
	if !id.IsHandle() && id.Type() == nil {
		return nil, fmt.Errorf("load type: invalid recipe ID")
	}
	if c := s.canonical; c != nil {
		return c.LoadType(ctx, id)
	}

	leaseCtx, release, err := withOperationLease(ctx)
	if err != nil {
		return nil, fmt.Errorf("load %s: acquire operation lease: %w", id.Display(), err)
	}
	ctx = leaseCtx
	defer func() {
		if releaseErr := release(context.WithoutCancel(ctx)); releaseErr != nil && rerr == nil {
			rerr = releaseErr
		}
	}()

	cache, cacheOp, sessionID, err := beginLoadTypeCacheOperation(ctx, id)
	if err != nil {
		return nil, err
	}
	defer func() {
		if cacheOp.finish(rerr == nil && ret != nil) {
			ret = nil
			rerr = fmt.Errorf("load %s: %w: %q", id.Display(), ErrCacheSessionReleased, sessionID)
		}
	}()
	if id.IsHandle() {
		res, err := cache.loadResultByResultID(ctx, sessionID, s, id.EngineResultID())
		if err != nil {
			return nil, err
		}
		if id.Type() != nil && id.Type().ToAST().NonNull {
			if derefCapable, ok := res.(interface{ withDerefViewAny() AnyResult }); ok {
				if shared := res.cacheSharedResult(); shared != nil {
					payload := shared.loadPayloadState()
					if inner, valid := derefTyped(payload.self); valid && inner != nil && inner.Type() != nil && inner.Type().Name() == id.Type().NamedType() {
						res = derefCapable.withDerefViewAny()
					}
				}
			}
		}
		if id.Type() != nil && !id.Type().ToAST().NonNull && res.Type() != nil && res.Type().NonNull && res.Type().Name() == id.Type().NamedType() {
			res = res.NullableWrapped()
		}
		if id.Type() != nil && res.Type() != nil && res.Type().Name() != id.Type().NamedType() {
			return nil, fmt.Errorf("load %s: expected %s, got %s", idInputDebugString(id), id.Type().ToAST(), res.Type())
		}
		return res, nil
	}

	state := &recipeLoadState{
		ctx:       ctx,
		srv:       s,
		cache:     cache,
		sessionID: sessionID,
		loads:     make(map[string]*recipeLoadFuture),
	}
	return state.load(id)
}

type recipeLoadFuture struct {
	done chan struct{}
	res  AnyResult
	err  error
}

type recipeLoadState struct {
	ctx       context.Context
	srv       *Server
	cache     *Cache
	sessionID string

	mu    sync.Mutex
	loads map[string]*recipeLoadFuture

	// heldBelow keeps namesHeldRunBelow of each ID asked about.
	heldBelow sync.Map
}

func (state *recipeLoadState) load(id *call.ID) (AnyResult, error) {
	if id == nil {
		return nil, nil
	}
	if id.IsHandle() {
		return state.srv.LoadType(state.ctx, id)
	}
	if id.Type() == nil {
		return nil, fmt.Errorf("load recipe: invalid ID")
	}

	// An encoded ID keeps one call for a recipe digest. Where it held two runs
	// of that call, it can't say which of the two each place took, and one of
	// them for both would be another computation than the ID's.
	if _, err := state.cache.takesByValue(state.sessionID, id.ValueDigests()); err != nil {
		return nil, fmt.Errorf("load %s: %w", idInputDebugString(id), err)
	}

	key := id.RecipeValueKey()
	state.mu.Lock()
	if future := state.loads[key]; future != nil {
		state.mu.Unlock()
		<-future.done
		return future.res, future.err
	}
	future := &recipeLoadFuture{done: make(chan struct{})}
	state.loads[key] = future
	state.mu.Unlock()

	future.res, future.err = state.loadRecipeVertex(id)
	close(future.done)
	return future.res, future.err
}

func (state *recipeLoadState) loadRecipeVertex(id *call.ID) (AnyResult, error) {
	callCtx := state.ctx
	// A lookup by recipe finds any run of the call. An ID that names no run of
	// the call that this cache holds, but one of a call below, is loaded from
	// its inputs, so that what it finds is over that run.
	if state.namesHeldRun(id) || !state.namesHeldRunBelow(id) {
		if hit, ok, err := state.cache.lookupCacheForDigests(callCtx, state.sessionID, state.srv, id.Digest(), id.ExtraDigests()); err != nil {
			return nil, fmt.Errorf("load %s: fast cache lookup: %w", idInputDebugString(id), err)
		} else if ok {
			return hit, nil
		}
	}

	if nth := int(id.Nth()); nth != 0 {
		receiver := id.Receiver()
		if receiver == nil {
			return nil, fmt.Errorf("load %s: nth selection missing receiver", idInputDebugString(id))
		}
		parent, err := state.load(receiver)
		if err != nil {
			return nil, fmt.Errorf("load %s: receiver: %w", idInputDebugString(id), err)
		}
		return state.srv.loadNthValue(callCtx, parent, nth, true)
	}

	// Resolve the defining module before inspecting the field's arguments: its
	// schema may mark IDs as lazy references. Provenance is authoritative even
	// when the bootstrap schema has a field or return type with the same name.
	srv := state.srv
	if mod := id.Module(); mod != nil && mod.ID() != nil && srv.resultServerForCall != nil {
		moduleResult, err := state.load(mod.ID())
		if err != nil {
			return nil, fmt.Errorf("load %s: module: %w", idInputDebugString(id), err)
		}
		resolved, err := srv.serverForRecipeModule(callCtx, id, moduleResult)
		if err != nil {
			return nil, fmt.Errorf("load %s: module schema: %w", idInputDebugString(id), err)
		}
		if resolved != nil {
			srv = resolved.Canonical()
		}
	}
	callCtx = srvToContext(callCtx, srv)

	// Lazy-ref args (e.g. LLM.withTools(object:)) are carried by reference:
	// not evaluated here, and reconstructed into the frame/selector as
	// unevaluated recipe IDs. Computed once and threaded through.
	lazyRefs := srv.lazyRefArgNames(id)

	inputIDs := state.directRecipeInputIDs(id, lazyRefs)
	loadedInputs := make(map[string]AnyResult, len(inputIDs))
	var loadedMu sync.Mutex
	eg, _ := errgroup.WithContext(state.ctx)
	for _, inputID := range inputIDs {
		inputID := inputID
		eg.Go(func() error {
			res, err := state.load(inputID)
			if err != nil {
				return err
			}
			loadedMu.Lock()
			loadedInputs[inputID.RecipeValueKey()] = res
			loadedMu.Unlock()
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return nil, fmt.Errorf("load %s: inputs: %w", idInputDebugString(id), err)
	}
	var base AnyResult
	if receiver := id.Receiver(); receiver != nil {
		base = loadedInputs[receiver.RecipeValueKey()]
		if base == nil {
			return nil, fmt.Errorf("load %s: missing loaded receiver", idInputDebugString(id))
		}
	} else {
		base = srv.root
	}

	baseObj, err := srv.toSelectable(callCtx, base)
	if err != nil {
		return nil, fmt.Errorf("load %s: instantiate base: %w", idInputDebugString(id), err)
	}
	frame, err := state.loadedResultCallFromRecipeID(id, loadedInputs, lazyRefs)
	if err != nil {
		return nil, fmt.Errorf("load %s: build result call: %w", idInputDebugString(id), err)
	}
	if spec, ok := declaringSpec(srv, id); ok {
		// The lookup below is by the key that the call had when it was made.
		spec.markCodeArgs(frame.Args)
	}
	callCtx = ContextWithCall(callCtx, frame)
	sel, err := selectorFromLoadedCall(callCtx, frame, baseObj, id, lazyRefs)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", idInputDebugString(id), err)
	}
	req := &CallRequest{ResultCall: frame}
	if hit, ok, err := state.cache.lookupCallRequest(callCtx, state.sessionID, srv, req); err != nil {
		return nil, fmt.Errorf("load %s: structural cache lookup: %w", idInputDebugString(id), err)
	} else if ok {
		return hit, nil
	}
	return baseObj.Select(callCtx, srv, sel)
}

func (state *recipeLoadState) directRecipeInputIDs(id *call.ID, lazyRefs map[string]bool) []*call.ID {
	if id == nil || id.IsHandle() {
		return nil
	}

	var inputIDs []*call.ID
	if receiver := id.Receiver(); receiver != nil {
		inputIDs = append(inputIDs, receiver)
	}
	if mod := id.Module(); mod != nil && mod.ID() != nil {
		inputIDs = append(inputIDs, mod.ID())
	}
	for _, arg := range id.Args() {
		if arg == nil {
			continue
		}
		if lazyRefs[arg.Name()] {
			// A lazy-ref argument is carried by reference, not evaluated:
			// skip gathering the IDs it depends on so loading the
			// receiver never re-runs the (possibly side-effecting, possibly
			// now-unreproducible) call that produced it.
			continue
		}
		gatherRecipeLiteralInputIDs(arg.Value(), &inputIDs)
	}
	for _, input := range id.ImplicitInputs() {
		if input == nil {
			continue
		}
		gatherRecipeLiteralInputIDs(input.Value(), &inputIDs)
	}
	return inputIDs
}

// lazyRefArgNames returns the set of the call's argument names that are
// marked LazyRef in the schema, resolved from the receiver's type
// without evaluating anything. Best-effort: if the field or its type can't be
// resolved from the schema (e.g. a module type not currently installed), the
// arguments are treated as normal (evaluated), preserving prior behavior.
func (s *Server) lazyRefArgNames(id *call.ID) map[string]bool {
	if id == nil || id.IsHandle() || len(id.Args()) == 0 {
		return nil
	}
	var parentType string
	if receiver := id.Receiver(); receiver != nil {
		if t := receiver.Type(); t != nil {
			parentType = t.NamedType()
		}
	} else {
		parentType = "Query"
	}
	if parentType == "" {
		return nil
	}
	objType, ok := s.ObjectType(parentType)
	if !ok {
		return nil
	}
	fieldSpec, ok := objType.FieldSpec(id.Field(), id.View())
	if !ok {
		return nil
	}
	var lazyRefs map[string]bool
	for _, argSpec := range fieldSpec.Args.inputs(id.View()) {
		if argSpec.LazyRef {
			if lazyRefs == nil {
				lazyRefs = make(map[string]bool)
			}
			lazyRefs[argSpec.Name] = true
		}
	}
	return lazyRefs
}

func gatherRecipeLiteralInputIDs(lit call.Literal, inputIDs *[]*call.ID) {
	switch v := lit.(type) {
	case *call.LiteralID:
		*inputIDs = append(*inputIDs, v.Value())
	case *call.LiteralList:
		for _, item := range v.Values() {
			gatherRecipeLiteralInputIDs(item, inputIDs)
		}
	case *call.LiteralObject:
		for _, field := range v.Args() {
			if field == nil {
				continue
			}
			gatherRecipeLiteralInputIDs(field.Value(), inputIDs)
		}
	}
}

func (state *recipeLoadState) loadedResultCallFromRecipeID(id *call.ID, loadedInputs map[string]AnyResult, lazyRefs map[string]bool) (*ResultCall, error) {
	if id == nil {
		return nil, nil
	}
	if id.IsHandle() {
		return nil, fmt.Errorf("handle-form IDs cannot be converted to result calls: %s", idInputDebugString(id))
	}

	var callType *ResultCallType
	if id.Type() != nil {
		callType = NewResultCallType(id.Type().ToAST())
	}
	frame := &ResultCall{
		Kind:         ResultCallKindField,
		Type:         callType,
		Field:        id.Field(),
		View:         id.View(),
		Nth:          id.Nth(),
		EffectIDs:    id.EffectIDs(),
		ExtraDigests: withoutValueDigests(id.ExtraDigests()),
	}
	if receiver := id.Receiver(); receiver != nil {
		receiverRef, err := state.loadedResultCallRefForRecipeID(receiver, loadedInputs)
		if err != nil {
			return nil, fmt.Errorf("receiver: %w", err)
		}
		frame.Receiver = receiverRef
	}
	if mod := id.Module(); mod != nil {
		modRef, err := state.loadedResultCallRefForRecipeID(mod.ID(), loadedInputs)
		if err != nil {
			return nil, fmt.Errorf("module: %w", err)
		}
		frame.Module = &ResultCallModule{
			ResultRef: modRef,
			Name:      mod.Name(),
			Ref:       mod.Ref(),
			Pin:       mod.Pin(),
		}
	}
	for _, arg := range id.Args() {
		var (
			converted *ResultCallArg
			err       error
		)
		if lazyRefs[arg.Name()] {
			// A lazy-ref argument was not evaluated, so it has no loaded
			// result to reference. Carry it through in pure recipe form so the
			// frame keeps the full argument structure (preserving call
			// identity) without requiring — or triggering — evaluation.
			value, litErr := resultCallLiteralFromRecipeLiteral(withLazyRefArg(state.ctx), arg.Value(), nil)
			if litErr != nil {
				err = litErr
			} else {
				converted = &ResultCallArg{
					Name:        arg.Name(),
					IsSensitive: arg.IsSensitive(),
					Value:       value,
				}
			}
		} else {
			converted, err = state.loadedResultCallArgFromRecipeArgument(arg, loadedInputs)
		}
		if err != nil {
			return nil, fmt.Errorf("arg %q: %w", arg.Name(), err)
		}
		frame.Args = append(frame.Args, converted)
	}
	for _, input := range id.ImplicitInputs() {
		converted, err := state.loadedResultCallArgFromRecipeArgument(input, loadedInputs)
		if err != nil {
			return nil, fmt.Errorf("implicit input %q: %w", input.Name(), err)
		}
		frame.ImplicitInputs = append(frame.ImplicitInputs, converted)
	}
	return frame, nil
}

// namesHeldRun reports whether id names a value of its call that this cache
// holds.
func (state *recipeLoadState) namesHeldRun(id *call.ID) bool {
	byValue, err := state.cache.takesByValue(state.sessionID, id.ValueDigests())
	// It fails only where the cache holds one of several.
	return byValue || err != nil
}

// namesHeldRunBelow reports whether id names a value this cache holds of any
// call below its own.
func (state *recipeLoadState) namesHeldRunBelow(id *call.ID) bool {
	if held, ok := state.heldBelow.Load(id); ok {
		return held.(bool)
	}
	held := slices.ContainsFunc(state.directRecipeInputIDs(id, nil), func(ref *call.ID) bool {
		return !ref.IsHandle() && ref.RecipeValueKey() != ref.Digest().String() &&
			(state.namesHeldRun(ref) || state.namesHeldRunBelow(ref))
	})
	state.heldBelow.Store(id, held)
	return held
}

// withoutValueDigests are the extra digests a call loaded from an ID takes of
// it: what the ID was taken over says which result to load, and is no fact
// about the call.
func withoutValueDigests(extras []call.ExtraDigest) []call.ExtraDigest {
	return slices.DeleteFunc(extras, func(extra call.ExtraDigest) bool {
		return extra.Label == call.ExtraDigestLabelValue
	})
}

func (state *recipeLoadState) loadedResultCallRefForRecipeID(id *call.ID, loadedInputs map[string]AnyResult) (*ResultCallRef, error) {
	if id == nil {
		return nil, nil
	}
	if id.IsHandle() {
		return nil, fmt.Errorf("handle-form IDs cannot be used as recipe input refs: %s", idInputDebugString(id))
	}

	res := loadedInputs[id.RecipeValueKey()]
	if res == nil {
		return nil, fmt.Errorf("missing loaded result for %s", id.Digest())
	}
	shared := res.cacheSharedResult()
	if shared == nil || shared.id == 0 {
		return nil, fmt.Errorf("loaded result for %s is not attached", id.Digest())
	}
	return &ResultCallRef{ResultID: uint64(shared.id), shared: shared}, nil
}

func (state *recipeLoadState) loadedResultCallArgFromRecipeArgument(arg *call.Argument, loadedInputs map[string]AnyResult) (*ResultCallArg, error) {
	if arg == nil {
		return nil, nil
	}
	value, err := state.loadedResultCallLiteralFromRecipeLiteral(arg.Value(), loadedInputs)
	if err != nil {
		return nil, err
	}
	return &ResultCallArg{
		Name:        arg.Name(),
		IsSensitive: arg.IsSensitive(),
		Value:       value,
	}, nil
}

func (state *recipeLoadState) loadedResultCallLiteralFromRecipeLiteral(lit call.Literal, loadedInputs map[string]AnyResult) (*ResultCallLiteral, error) {
	switch v := lit.(type) {
	case nil:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	case *call.LiteralNull:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindNull}, nil
	case *call.LiteralBool:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindBool, BoolValue: v.Value()}, nil
	case *call.LiteralInt:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindInt, IntValue: v.Value()}, nil
	case *call.LiteralFloat:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindFloat, FloatValue: v.Value()}, nil
	case *call.LiteralString:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindString, StringValue: v.Value()}, nil
	case *call.LiteralBytes:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindBytes, BytesValue: v.Value()}, nil
	case *call.LiteralEnum:
		return &ResultCallLiteral{Kind: ResultCallLiteralKindEnum, EnumValue: v.Value()}, nil
	case *call.LiteralDigestedString:
		return &ResultCallLiteral{
			Kind:                 ResultCallLiteralKindDigestedString,
			DigestedStringValue:  v.Value(),
			DigestedStringDigest: v.Digest(),
		}, nil
	case *call.LiteralID:
		resultRef, err := state.loadedResultCallRefForRecipeID(v.Value(), loadedInputs)
		if err != nil {
			return nil, err
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindResultRef,
			ResultRef: resultRef,
		}, nil
	case *call.LiteralList:
		items := make([]*ResultCallLiteral, 0, v.Len())
		for _, item := range v.Values() {
			converted, err := state.loadedResultCallLiteralFromRecipeLiteral(item, loadedInputs)
			if err != nil {
				return nil, err
			}
			items = append(items, converted)
		}
		return &ResultCallLiteral{
			Kind:      ResultCallLiteralKindList,
			ListItems: items,
		}, nil
	case *call.LiteralObject:
		fields := make([]*ResultCallArg, 0, v.Len())
		for _, field := range v.Args() {
			converted, err := state.loadedResultCallArgFromRecipeArgument(field, loadedInputs)
			if err != nil {
				return nil, fmt.Errorf("field %q: %w", field.Name(), err)
			}
			fields = append(fields, converted)
		}
		return &ResultCallLiteral{
			Kind:         ResultCallLiteralKindObject,
			ObjectFields: fields,
		}, nil
	default:
		return nil, fmt.Errorf("unsupported recipe literal %T", lit)
	}
}

func selectorFromLoadedCall(ctx context.Context, frame *ResultCall, baseObj AnyObjectResult, recipeID *call.ID, lazyRefs map[string]bool) (Selector, error) {
	if frame == nil {
		return Selector{}, fmt.Errorf("nil result call")
	}
	view := frame.View
	fieldSpec, ok := baseObj.ObjectType().FieldSpec(frame.Field, view)
	if !ok {
		return Selector{}, fmt.Errorf("field %q not found on %s", frame.Field, baseObj.Type().Name())
	}
	if ctx.Value(replayableRecipeKey{}) == true && fieldSpec.NotReplayable != "" {
		return Selector{}, fmt.Errorf("field %s is not replayable: %s", frame.Field, fieldSpec.NotReplayable)
	}
	// Lazy-ref args are decoded straight from the recipe ID's literals
	// (yielding unevaluated recipe IDs) instead of from the frame, since the
	// frame's ref would resolve to an evaluated result that was intentionally
	// never produced.
	var recipeArgLiterals map[string]call.Literal
	if recipeID != nil && len(lazyRefs) > 0 {
		recipeArgLiterals = make(map[string]call.Literal, len(lazyRefs))
		for _, arg := range recipeID.Args() {
			if arg != nil && lazyRefs[arg.Name()] {
				recipeArgLiterals[arg.Name()] = arg.Value()
			}
		}
	}
	args := make([]NamedInput, 0, len(frame.Args))
	for _, argSpec := range fieldSpec.Args.inputs(view) {
		if lazyRefs[argSpec.Name] {
			lit, ok := recipeArgLiterals[argSpec.Name]
			if !ok {
				continue
			}
			// ToInput keeps IDs in unevaluated recipe form, so the lazy-ref
			// arg decodes to a recipe ID rather than resolving to an evaluated
			// result that was intentionally never produced.
			input, err := argSpec.Type.Decoder().DecodeInput(lit.ToInput())
			if err != nil {
				return Selector{}, fmt.Errorf("request lazy-ref arg %q value as %T (%s) using %T: %w", argSpec.Name, argSpec.Type, argSpec.Type.Type(), argSpec.Type.Decoder(), err)
			}
			args = append(args, NamedInput{Name: argSpec.Name, Value: input})
			continue
		}
		var frameArg *ResultCallArg
		for _, arg := range frame.Args {
			if arg != nil && arg.Name == argSpec.Name {
				frameArg = arg
				break
			}
		}
		if frameArg == nil {
			continue
		}
		inputVal, err := inputValueFromResultCallLiteral(ctx, frameArg.Value)
		if err != nil {
			return Selector{}, fmt.Errorf("request arg %q literal input: %w", argSpec.Name, err)
		}
		input, err := argSpec.Type.Decoder().DecodeInput(inputVal)
		if err != nil {
			return Selector{}, fmt.Errorf("request arg %q value as %T (%s) using %T: %w", argSpec.Name, argSpec.Type, argSpec.Type.Type(), argSpec.Type.Decoder(), err)
		}
		args = append(args, NamedInput{Name: argSpec.Name, Value: input})
	}
	return Selector{
		Field: frame.Field,
		Args:  args,
		Nth:   int(frame.Nth),
		View:  view,
	}, nil
}

// SelectorFromCall is the selector that makes the call of frame again on
// baseObj, with the arguments that frame records and no others. An argument
// left to its default stays left to it: a dynamic input can tell the two
// apart. A volatile argument isn't recorded, so the caller passes it on.
func SelectorFromCall(ctx context.Context, frame *ResultCall, baseObj AnyObjectResult) (Selector, error) {
	return selectorFromLoadedCall(ctx, frame, baseObj, nil, nil)
}

// Select evaluates a series of chained field selections starting from the
// given object and assigns the final result value into dest.
//
//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (s *Server) Select(ctx context.Context, self AnyObjectResult, dest any, sels ...Selector) (rerr error) {
	ctx = srvToContext(ctx, s)
	if isNonInternal(ctx) {
		// We only want "non internal" to apply to the immediate call, so flip it
		// from here on; it already did its job in avoiding the withInternal below.
		//
		// FIXME: this is an absurd dance, we should maybe just remove the
		// auto-Internaling, but that'll be a game of wack-a-mole
		ctx = withoutNonInternalTelemetry(ctx)
	} else {
		// Annotate ctx with the internal flag so we can distinguish self-calls from
		// user-calls in the UI.
		//
		// Only do this if we haven't been explicitly told not to (internal=false).
		ctx = withInternal(ctx)
	}

	leaseCtx, release, err := withOperationLease(ctx)
	if err != nil {
		return fmt.Errorf("acquire operation lease: %w", err)
	}
	ctx = leaseCtx
	defer func() {
		if releaseErr := release(context.WithoutCancel(ctx)); releaseErr != nil && rerr == nil {
			rerr = releaseErr
		}
	}()

	ctx = resultScopeFromReceiver(ctx, self)
	if len(sels) == 0 {
		self, err = scopeObject(ctx, s, self)
		if err != nil {
			return err
		}
	}
	var res AnyResult = self
	for i, sel := range sels {
		ctx = resultScopeFromReceiver(ctx, self)
		nth := sel.Nth
		// if we are selecting the nth element, then select the parent list first and
		// grab the NthValue below
		if nth != 0 {
			sel.Nth = 0
		}
		var err error
		res, err = self.Select(ctx, s, sel)
		if err != nil {
			return err
		}

		if res == nil {
			// null result; nothing to do
			return nil
		}
		unwrap := res.Unwrap()
		if unwrap == nil {
			if shared := res.cacheSharedResult(); shared != nil {
				state := shared.loadPayloadState()
				if state.isObject {
					typeName := sharedResultObjectTypeName(shared, state)
					return fmt.Errorf(
						"select %s returned unresolved object-typed result %q (shared result %d: hasValue=%t, persistedEnvelope=%t)",
						sel.Field,
						typeName,
						shared.id,
						state.hasValue,
						state.persistedEnvelope != nil,
					)
				}
			}
			if _, ok := res.(AnyObjectResult); ok {
				typeName := ""
				if shared := res.cacheSharedResult(); shared != nil {
					payload := shared.loadPayloadState()
					typeName = sharedResultObjectTypeName(shared, payload)
					return fmt.Errorf(
						"select %s returned unresolved object result %q (shared result %d: hasValue=%t, persistedEnvelope=%t)",
						sel.Field,
						typeName,
						shared.id,
						payload.hasValue,
						payload.persistedEnvelope != nil,
					)
				}
				return fmt.Errorf("select %s returned unresolved object result %q", sel.Field, typeName)
			}
			// null scalar result; nothing to do
			return nil
		}

		if nth != 0 {
			res, err = s.loadNthValue(ctx, res, nth, true)
			if err != nil {
				return err
			}
		}

		destV := reflect.ValueOf(dest).Elem()
		if res.Type().Elem != nil {
			if i+1 < len(sels) {
				return fmt.Errorf("cannot sub-select enum of %s", res.Type())
			}
			if destV.Type().Kind() != reflect.Slice {
				// assigning to something like dagql.Typed, don't need to enumerate
				break
			}
			isObj := s.isObjectType(res.Type().Elem.Name())
			enum, isEnum := res.Unwrap().(Enumerable)
			if !isEnum {
				return fmt.Errorf("cannot assign non-Enumerable %T to %s", res, destV.Type())
			}
			// HACK: list of objects must be the last selection right now unless nth used in Selector.
			if i+1 < len(sels) {
				return fmt.Errorf("cannot sub-select enum of %s", res.Type())
			}
			for nth := 1; nth <= enum.Len(); nth++ {
				val, err := s.loadNthValue(ctx, res, nth, false)
				if err != nil {
					return err
				}
				if val == nil || val.Unwrap() == nil {
					if err := appendAssign(destV, nil); err != nil {
						return err
					}
					continue
				}
				if isObj {
					val, err = s.toSelectable(ctx, val)
					if err != nil {
						return fmt.Errorf("select %dth array element: %w", nth, err)
					}
				}
				if err := appendAssign(destV, val); err != nil {
					return err
				}
			}
			return nil
		} else if s.isObjectType(res.Type().Name()) {
			// if the result is an Object, set it as the next selection target, and
			// assign res to the "hydrated" Object
			self, err = s.toSelectable(ctx, res)
			if err != nil {
				return err
			}
			res = self
		} else if i+1 < len(sels) {
			// if the result is not an object and there are further selections,
			// that's a logic error.
			return fmt.Errorf("cannot sub-select %s", res.Type())
		}
	}

	return assign(reflect.ValueOf(dest).Elem(), res)
}

func (s *Server) isObjectType(typeName string) bool {
	if _, ok := s.ObjectType(typeName); ok {
		return true
	}
	// Interface types also need to be treated as "object-like" for selection purposes,
	// since their values are concrete objects that support field selection.
	if _, ok := s.InterfaceType(typeName); ok {
		return true
	}
	return false
}

// Attach an install hook
func (s *Server) AddInstallHook(hook InstallHook) {
	s.installLock.Lock()
	s.installHooks = append(s.installHooks, hook)
	s.installLock.Unlock()
}

func LoadIDs[T Typed](ctx context.Context, srv *Server, ids []ID[T]) ([]T, error) {
	out := make([]T, len(ids))
	eg := new(errgroup.Group)
	for i, id := range ids {
		eg.Go(func() error {
			val, err := id.Load(ctx, srv)
			if err != nil {
				return err
			}
			out[i] = val.Self()
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return out, err
	}
	return out, nil
}

func LoadIDResults[T Typed](ctx context.Context, srv *Server, ids []ID[T]) ([]ObjectResult[T], error) {
	out := make([]ObjectResult[T], len(ids))
	eg := new(errgroup.Group)
	for i, id := range ids {
		eg.Go(func() error {
			val, err := id.Load(ctx, srv)
			if err != nil {
				return err
			}
			out[i] = val
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return out, err
	}
	return out, nil
}

type callCtx struct{}

type trivialFieldCtx struct{}

func ContextWithCall(ctx context.Context, call *ResultCall) context.Context {
	return context.WithValue(ctx, callCtx{}, call)
}

func ContextWithTrivialField(ctx context.Context) context.Context {
	return context.WithValue(ctx, trivialFieldCtx{}, true)
}

func CurrentFieldIsTrivial(ctx context.Context) bool {
	trivial, _ := ctx.Value(trivialFieldCtx{}).(bool)
	return trivial
}

type callerRecipeCtx struct{}

// ContextWithCallerRecipe returns ctx naming recipe as the caller of the
// cached calls made under it (CallerRecipe): the cache installs each cached
// call's recipe for the calls its resolver makes, and a module's client
// installs its function call's for the calls the module makes.
func ContextWithCallerRecipe(ctx context.Context, recipe digest.Digest) context.Context {
	return context.WithValue(ctx, callerRecipeCtx{}, recipe)
}

// CallerRecipe returns the recipe digest of the nearest enclosing cached
// call (ContextWithCallerRecipe), or "" at a session's top.
func CallerRecipe(ctx context.Context) digest.Digest {
	recipe, _ := ctx.Value(callerRecipeCtx{}).(digest.Digest)
	return recipe
}

func CurrentCall(ctx context.Context) *ResultCall {
	val := ctx.Value(callCtx{})
	if val == nil {
		return nil
	}
	return val.(*ResultCall)
}

// ChildFieldCall derives the call frame for a child field selection while
// preserving the receiver lineage, module, and view from the parent call.
func ChildFieldCall(parent *ResultCall, field string, fieldType *ast.Type) *ResultCall {
	if parent == nil {
		return nil
	}
	return childFieldCall(parent, &ResultCallRef{Call: parent.clone()}, field, fieldType)
}

// ChildFieldCallForResult derives the call frame for a child field selection
// of an attached result, naming the result itself as the receiver. Deriving it
// from the result's recipe would fail to find a result that has expired, and
// could find a different one.
func ChildFieldCallForResult(parent AnyResult, field string, fieldType *ast.Type) (*ResultCall, error) {
	if parent == nil {
		return nil, nil
	}
	shared := parent.cacheSharedResult()
	frame := shared.loadResultCall()
	if frame == nil {
		return nil, fmt.Errorf("result %T has no call frame", parent)
	}
	if shared.id == 0 {
		return ChildFieldCall(frame, field, fieldType), nil
	}
	return childFieldCall(frame, &ResultCallRef{ResultID: uint64(shared.id), shared: shared}, field, fieldType), nil
}

// ChildFieldCallForRef derives the call frame for a child field selection when
// a wrapper holds its source as a reference to an attached result: the child
// keeps that result as its receiver.
func ChildFieldCallForRef(parent *ResultCall, source *ResultCallRef, field string, fieldType *ast.Type) *ResultCall {
	if source == nil || source.ResultID == 0 {
		return ChildFieldCall(parent, field, fieldType)
	}
	return childFieldCall(parent, source.cloneWith(newResultCallCloneMemo()), field, fieldType)
}

func childFieldCall(parent *ResultCall, receiver *ResultCallRef, field string, fieldType *ast.Type) *ResultCall {
	return &ResultCall{
		Kind:     ResultCallKindField,
		Type:     NewResultCallType(fieldType),
		Field:    field,
		View:     parent.View,
		Receiver: receiver,
		Module:   parent.Module.clone(),
	}
}

type srvCtx struct{}

type cacheCtx struct{}

func ContextWithCache(ctx context.Context, cache *Cache) context.Context {
	return context.WithValue(ctx, cacheCtx{}, cache)
}

func EngineCache(ctx context.Context) (*Cache, error) {
	val := ctx.Value(cacheCtx{})
	if val == nil {
		return nil, fmt.Errorf("no dagql cache in context")
	}
	return val.(*Cache), nil
}

// ContextWithServer returns ctx with srv as its current dagql server, as a
// resolver called by srv sees it.
func ContextWithServer(ctx context.Context, srv *Server) context.Context {
	return srvToContext(ctx, srv)
}

func srvToContext(ctx context.Context, srv *Server) context.Context {
	if CurrentDagqlServer(ctx) == srv {
		return ctx
	}
	return context.WithValue(ctx, srvCtx{}, srv)
}

func CurrentDagqlServer(ctx context.Context) *Server {
	val := ctx.Value(srvCtx{})
	if val == nil {
		return nil
	}
	return val.(*Server)
}

// NewResultForCurrentCall creates a new Result that's set to the current call
// from the given self value.
func NewResultForCurrentCall[T Typed](
	ctx context.Context,
	self T,
) (Result[T], error) {
	return NewResultForCall(self, CurrentCall(ctx))
}

// NewResultForCall creates a new Result with the given call and self value.
func NewResultForCall[T Typed](
	self T,
	call *ResultCall,
) (res Result[T], _ error) {
	if call == nil {
		return res, errors.New("call is nil")
	}

	// check that we aren't trying to create a Result for a Result itself
	if _, ok := any(self).(AnyResult); ok {
		return res, fmt.Errorf("cannot create Result for %T, it is already a Result", self)
	}

	// The call is the request's, as NewResultForCurrentCall passes it, so this
	// is where its strings stop being slices of the request's text.
	return newResultWithFrame(call.cloneDetached(), self), nil
}

func NewObjectResultForCurrentCall[T Typed](
	ctx context.Context,
	srv *Server,
	self T,
) (ObjectResult[T], error) {
	return NewObjectResultForCall(self, srv, CurrentCall(ctx))
}

func NewObjectResultForCall[T Typed](
	self T,
	srv *Server,
	call *ResultCall,
) (res ObjectResult[T], _ error) {
	objType, ok := srv.ObjectType(self.Type().Name())
	if !ok {
		return res, fmt.Errorf("unknown type %q", self.Type().Name())
	}
	class, ok := objType.(Class[T])
	if !ok {
		return res, fmt.Errorf("not a Class: %T", objType)
	}

	inst, err := NewResultForCall(self, call)
	if err != nil {
		return res, err
	}
	inst.shared.setObjClass(class)

	return ObjectResult[T]{
		Result: inst,
		class:  class,
	}, nil
}

func idToPath(id *call.ID) ast.Path {
	path := ast.Path{}
	if id == nil { // Query
		return path
	}
	if id.Receiver() != nil {
		path = idToPath(id.Receiver())
	}
	path = append(path, ast.PathName(id.Field()))
	if id.Nth() != 0 {
		path = append(path, ast.PathIndex(id.Nth()-1))
	}
	return path
}

// resultPath derives the GraphQL error path of self by walking only the
// receiver chain of its call frames, avoiding full RecipeID reconstruction
// (arguments, modules, digests, and value keys) on error paths.
func resultPath(ctx context.Context, self AnyObjectResult) (ast.Path, bool) {
	if self == nil {
		return nil, false
	}
	shared := self.cacheSharedResult()
	if shared == nil {
		recipeID, err := self.RecipeID(ctx)
		if err != nil {
			return nil, false
		}
		return idToPath(recipeID), true
	}
	frame := shared.loadResultCall()
	if frame == nil {
		return nil, false
	}
	type step struct {
		field string
		nth   int64
	}
	var (
		c     *Cache
		seen  map[sharedResultID]struct{}
		steps []step
	)
	for cur := frame; cur != nil; {
		field := cur.Field
		if cur.Kind == ResultCallKindSynthetic {
			field = cur.SyntheticOp
		}
		if field == "" {
			return nil, false
		}
		if !standsForReceiver(cur) {
			steps = append(steps, step{field: field, nth: cur.Nth})
		}
		if cur.Receiver == nil {
			break
		}
		if err := cur.Receiver.Validate(); err != nil {
			return nil, false
		}
		if cur.Receiver.Call != nil {
			cur = cur.Receiver.Call
			continue
		}
		refID := sharedResultID(cur.Receiver.ResultID)
		if shared.id != 0 && refID == shared.id {
			return nil, false
		}
		if seen == nil {
			seen = map[sharedResultID]struct{}{}
		}
		if _, dup := seen[refID]; dup {
			return nil, false
		}
		seen[refID] = struct{}{}
		next := cur.Receiver.loadSharedCall()
		if next == nil {
			if c == nil {
				var err error
				c, err = EngineCache(ctx)
				if err != nil {
					return nil, false
				}
			}
			next = c.resultCallByResultID(refID)
		}
		if next == nil {
			return nil, false
		}
		cur = next
	}
	path := make(ast.Path, 0, len(steps)+1)
	for i := len(steps) - 1; i >= 0; i-- {
		path = append(path, ast.PathName(steps[i].field))
		if steps[i].nth != 0 {
			path = append(path, ast.PathIndex(steps[i].nth-1))
		}
	}
	return path, true
}

func gqlErr(rerr error, path ast.Path) *gqlerror.Error {
	var gqlErr *gqlerror.Error
	if errors.As(rerr, &gqlErr) {
		if len(gqlErr.Path) == 0 {
			gqlErr.Path = path
		}
		return gqlErr
	}
	gqlErr = &gqlerror.Error{
		Err:     rerr,
		Message: rerr.Error(),
		Path:    path,
	}
	var ext ExtendedError
	if errors.As(rerr, &ext) {
		gqlErr.Extensions = ext.Extensions()
	}
	return gqlErr
}

func (s *Server) resolvePath(ctx context.Context, self AnyObjectResult, sel Selection) (res any, rerr error) {
	ctx = resultScopeFromReceiver(ctx, self)
	defer func() {
		if r := recover(); r != nil {
			rerr = PanicError{
				Cause:     r,
				Self:      self,
				Selection: sel,
				Stack:     debug.Stack(),
			}
		}

		if rerr != nil {
			var existing *gqlerror.Error
			if errors.As(rerr, &existing) && len(existing.Path) > 0 {
				rerr = existing
				return
			}
			queryPath, ok := resultPath(ctx, self)
			if ok {
				queryPath = append(queryPath, ast.PathName(sel.Name()))
			} else {
				queryPath = ast.Path{ast.PathName(sel.Name())}
			}
			rerr = gqlErr(rerr, queryPath)
		}
	}()

	if sel.Selector.Nth != 0 {
		// NOTE: this is explicitly not handled - but it's fine because
		// resolvePath is called from selectors from field parsing, so we
		// shouldn't hit this in practice
		return nil, fmt.Errorf("cannot resolve selector path with nth")
	}

	// __typename returns the concrete type name of the current object.
	if sel.Selector.Field == "__typename" {
		return self.ObjectType().TypeName(), nil
	}

	leaseCtx, release, err := withOperationLease(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire operation lease: %w", err)
	}
	ctx = leaseCtx
	defer func() {
		if releaseErr := release(context.WithoutCancel(ctx)); releaseErr != nil && rerr == nil {
			rerr = releaseErr
		}
	}()

	val, err := self.Select(ctx, s, sel.Selector)
	if err != nil {
		return nil, err
	}

	if val == nil || val.Unwrap() == nil {
		// a nil value ignores all sub-selections
		return nil, nil
	}

	enum, ok := val.Unwrap().(Enumerable)
	if ok {
		// we're sub-selecting into an enumerable value, so we need to resolve each
		// element

		if len(sel.Subselections) == 0 {
			return s.resolveLeafList(ctx, val, enum)
		}

		return s.resolveList(ctx, val, enum, sel.Subselections, true)
	}

	if len(sel.Subselections) == 0 {
		// Check if the value is an object type that requires sub-selections.
		// Without this check, returning an object without sub-selections
		// leads to a cryptic JSON marshal error because object values
		// contain function closures that can't be serialized.
		if _, ok := val.(AnyObjectResult); ok {
			return nil, fmt.Errorf("field %q of type %q must have a selection of subfields", sel.Selector.Field, val.Type().Name())
		}
		if _, ok := s.ObjectType(val.Type().Name()); ok {
			return nil, fmt.Errorf("field %q of type %q must have a selection of subfields", sel.Selector.Field, val.Type().Name())
		}
		return viewLeaf(val.Unwrap(), s.View)
	}

	// instantiate the return value so we can sub-select
	node, err := s.toSelectable(ctx, val)
	if err != nil {
		return nil, fmt.Errorf("instantiate: %w", err)
	}

	return s.Resolve(ctx, node, sel.Subselections...)
}

// resolveList resolves the subselections on each item of a list. An item that
// is a list itself is resolved the same way, so a list of lists of objects can
// be selected into at any depth. The caller's list resolves its items in
// parallel, in the list's start order (see ScheduledEnumerable): the pool
// starts tasks in the order they are given. An inner list resolves its items
// one after another, in the same order, inside its position's goroutine, so
// the number of goroutines doesn't multiply with depth.
func (s *Server) resolveList(ctx context.Context, list AnyResult, enum Enumerable, subselections []Selection, parallel bool) ([]any, error) {
	length := enum.Len()
	order, err := startOrder(enum, length)
	if err != nil {
		return nil, err
	}
	results := make([]any, length) // TODO subtle: favor [] over null result
	resolveItem := func(nth int) error {
		elemVal, err := s.loadNthValue(ctx, list, nth, false)
		if err != nil {
			return err
		}
		if elemVal == nil {
			results[nth-1] = nil
			return nil
		}
		// An item whose type is a list is a list. An object that also
		// enumerates is still selected as the object.
		if innerEnum, ok := elemVal.Unwrap().(Enumerable); ok && elemVal.Type().Elem != nil {
			res, err := s.resolveList(ctx, elemVal, innerEnum, subselections, false)
			if err != nil {
				return err
			}
			results[nth-1] = res
			return nil
		}
		node, err := s.toSelectable(ctx, elemVal)
		if err != nil {
			return fmt.Errorf("instantiate %dth array element: %w", nth, err)
		}
		res, err := s.Resolve(ctx, node, subselections...)
		if err != nil {
			return err
		}
		results[nth-1] = res
		return nil
	}
	if !parallel {
		for _, nth := range order {
			if err := resolveItem(nth); err != nil {
				return nil, err
			}
		}
		return results, nil
	}
	p := pool.New().WithErrors().WithMaxGoroutines(maxConcurrentResolvers)
	for _, nth := range order {
		p.Go(func() error { return resolveItem(nth) })
	}
	if err := p.Wait(); err != nil {
		return nil, err
	}
	return results, nil
}

// ToSelectable converts an AnyResult to an AnyObjectResult if possible.
func (s *Server) ToSelectable(ctx context.Context, val AnyResult) (AnyObjectResult, error) {
	return s.toSelectable(ctx, val)
}

func (s *Server) toSelectable(ctx context.Context, val AnyResult) (AnyObjectResult, error) {
	if sel, ok := val.(AnyObjectResult); ok {
		// We always support returning something that's already Selectable, e.g. an
		// object loaded from its ID.
		return sel, nil
	}

	className := val.Type().Name()
	if class, ok := s.ObjectType(className); ok {
		return class.New(val)
	}
	// Current server doesn't know the type; fall back to the class captured on
	// the result's shared payload when it was first wrapped, while its server
	// is alive. This handles cross-module cases where the concrete type lives
	// in a module not installed in this server's schema.
	shared := val.cacheSharedResult()
	if shared != nil {
		if class, ok := shared.loadPayloadState().objClass.load(className); ok {
			return class.New(val)
		}
	}
	// Last resort: rebuild a dep-aware resolver from the result's call frame.
	// Reached when the captured class's server is gone or class capture missed
	// a path; once we resolve here we remember the class on the shared so
	// subsequent hits skip this branch while its server is alive.
	if shared != nil && s.resultServerForCall != nil {
		depResolver, err := resolverForSharedResultObject(ctx, s, shared, className)
		if err != nil {
			return nil, fmt.Errorf("toSelectable %q: resolve type from the result's call graph: %w", className, err)
		}
		if depResolver != nil {
			if class, ok := depResolver.ObjectType(className); ok {
				shared.setObjClass(class)
				return class.New(val)
			}
		}
	}
	return nil, fmt.Errorf("toSelectable: unknown type %q", className)
}

// typeConditionMatches returns true if the given type condition (from a
// fragment spread or inline fragment) matches the given object type name.
//
// A match occurs if:
// - The condition is empty (unconditional).
// - The condition is the exact object type name.
// - The condition names an interface that the object type implements.
func (s *Server) typeConditionMatches(condition string, objectTypeName string) bool {
	if condition == "" {
		return true
	}
	if condition == objectTypeName {
		return true
	}
	// Check if condition names an interface that this object implements.
	conditionIface, conditionIsIface := s.InterfaceType(condition)
	if conditionIsIface && conditionIface.HasImplementor(objectTypeName) {
		return true
	}
	// Check if objectTypeName is an interface and condition is one of its
	// implementors. This handles inline fragments like `... on Point` when
	// the current selection context is an interface like `Node`.
	objectIface, objectIsIface := s.InterfaceType(objectTypeName)
	if objectIsIface && objectIface.HasImplementor(condition) {
		return true
	}
	// Two interface types overlap if they share at least one possible runtime
	// implementation. This keeps parse-time filtering permissive enough for
	// fragments like `node { ... on SomeInterface { id } }` even when neither
	// interface directly implements the other.
	if conditionIsIface && objectIsIface {
		for implementor := range conditionIface.Implementors() {
			if objectIface.HasImplementor(implementor) {
				return true
			}
		}
	}
	return false
}

// SelectorViewFunc picks the view a GraphQL selection of typeName.field
// records and resolves at, instead of the server's: ok is false to keep the
// server's view.
type SelectorViewFunc func(typeName, field string) (view call.View, ok bool)

type selectorViewsCtx struct{}

// ContextWithSelectorViews makes the GraphQL queries executed with ctx select
// the view-scoped fields fn picks at the view it picks rather than the
// server's, so their calls (IDs and cache keys) record that view. A field
// that doesn't exist at the picked view keeps the server's.
func ContextWithSelectorViews(ctx context.Context, fn SelectorViewFunc) context.Context {
	return context.WithValue(ctx, selectorViewsCtx{}, fn)
}

// selectorView is the view a view-scoped selection sel of class records: the
// one ContextWithSelectorViews picks, or sel's own.
func selectorView(ctx context.Context, class ObjectType, sel Selector) call.View {
	fn, _ := ctx.Value(selectorViewsCtx{}).(SelectorViewFunc)
	if fn == nil {
		return sel.View
	}
	view, ok := fn(class.TypeName(), sel.Field)
	if !ok || view == sel.View {
		return sel.View
	}
	if spec, ok := class.FieldSpec(sel.Field, view); !ok || spec.ViewFilter == nil {
		return sel.View
	}
	return view
}

func (s *Server) parseASTSelections(ctx context.Context, gqlOp *graphql.OperationContext, self *ast.Type, astSels ast.SelectionSet) ([]Selection, error) {
	vars := gqlOp.Variables

	// fieldParser is the common interface for parsing fields from objects and interfaces.
	type fieldParser interface {
		ParseField(ctx context.Context, view call.View, astField *ast.Field, vars map[string]any) (Selector, *ast.Type, error)
	}

	s.installLock.RLock()
	class := s.objects[self.Name()]
	iface := s.interfaces[self.Name()]
	s.installLock.RUnlock()

	var parser fieldParser
	if class != nil {
		parser = class
	} else if iface != nil {
		parser = iface
	} else {
		return nil, fmt.Errorf("parseASTSelections: not an Object or Interface type: %q", self.Name())
	}

	sels := []Selection{}
	for _, sel := range astSels {
		switch x := sel.(type) {
		case *ast.Field:
			// __typename is a built-in meta-field on every object/interface type.
			if x.Name == "__typename" {
				sels = append(sels, Selection{
					Alias:    x.Alias,
					Selector: Selector{Field: "__typename"},
				})
				continue
			}
			sel, resType, err := parser.ParseField(ctx, s.View, x, vars)
			if err != nil {
				return nil, fmt.Errorf("parse field %q: %w", x.Name, err)
			}
			if sel.View != "" && class != nil {
				sel.View = selectorView(ctx, class, sel)
			}
			var subsels []Selection
			if len(x.SelectionSet) > 0 {
				subsels, err = s.parseASTSelections(ctx, gqlOp, resType, x.SelectionSet)
				if err != nil {
					return nil, err
				}
			}

			sels = append(sels, Selection{
				Alias:         x.Alias,
				Selector:      sel,
				Subselections: subsels,
			})
		case *ast.FragmentSpread:
			fragment := gqlOp.Doc.Fragments.ForName(x.Name)
			if fragment == nil {
				return nil, fmt.Errorf("unknown fragment: %s", x.Name)
			}
			// Check type condition: only include if the fragment's type matches
			// the current object type (or is empty / matches an interface).
			if s.typeConditionMatches(fragment.TypeCondition, self.Name()) {
				if len(fragment.SelectionSet) > 0 {
					// Parse against the fragment's type condition if it differs
					// from the current context (e.g. narrowing from an interface).
					fragSelf := self
					if fragment.TypeCondition != "" && fragment.TypeCondition != self.Name() {
						fragSelf = &ast.Type{NamedType: fragment.TypeCondition, NonNull: true}
					}
					subsels, err := s.parseASTSelections(ctx, gqlOp, fragSelf, fragment.SelectionSet)
					if err != nil {
						return nil, err
					}
					subsels = addTypeCondition(subsels, fragment.TypeCondition)
					sels = append(sels, subsels...)
				}
			}
		case *ast.InlineFragment:
			// If the type condition matches (or is empty), recurse into its selections.
			if x.TypeCondition == "" || s.typeConditionMatches(x.TypeCondition, self.Name()) {
				if len(x.SelectionSet) > 0 {
					// Parse against the type condition if it narrows from the
					// current context (e.g. `... on Point` within a Node).
					fragSelf := self
					if x.TypeCondition != "" && x.TypeCondition != self.Name() {
						fragSelf = &ast.Type{NamedType: x.TypeCondition, NonNull: true}
					}
					subsels, err := s.parseASTSelections(ctx, gqlOp, fragSelf, x.SelectionSet)
					if err != nil {
						return nil, err
					}
					subsels = addTypeCondition(subsels, x.TypeCondition)
					sels = append(sels, subsels...)
				}
			}
		default:
			return nil, fmt.Errorf("unknown field type: %T", x)
		}
	}

	return sels, nil
}

func addTypeCondition(sels []Selection, condition string) []Selection {
	if condition == "" {
		return sels
	}
	for i := range sels {
		sels[i].TypeConditions = append(sels[i].TypeConditions, condition)
	}
	return sels
}

// Selection represents a selection of a field on an object.
type Selection struct {
	Alias          string
	Selector       Selector
	Subselections  []Selection
	TypeConditions []string
}

// Name returns the name of the selection, which is either the alias or the
// field name.
func (sel Selection) Name() string {
	if sel.Alias != "" {
		return sel.Alias
	}
	return sel.Selector.Field
}

// Selector specifies how to retrieve a value from an Result.
type Selector struct {
	Field string
	Args  []NamedInput
	Nth   int
	View  call.View

	// ReadVerifyNoExec asks that the call be answered from the cache alone:
	// if it would have to run anything, it fails with a miss instead. It is
	// copied onto the call's request only (CallRequest.ReadVerifyNoExec), never
	// onto the context, so nothing that does run inherits it.
	ReadVerifyNoExec bool

	// ReadVerifyManifest asks for the same, but only for a call whose field
	// gave it a manifest digest (call.ExtraDigestLabelManifest). Such a call
	// is found by that digest when the cache holds a result of the same files.
	// When it holds none, running the call would read the files to find out
	// whether they are those of a record, which a caller checking a record
	// against them has no need of: the miss carries the digest, which a record
	// holds or does not.
	ReadVerifyManifest bool

	// NoTelemetry shows no span for this call, as FieldSpec.NoTelemetry does
	// for every call of a field: a caller's own span stands for it. The call
	// still reports its cache decision. Like ReadVerifyNoExec it is copied
	// onto the call's request only, so the calls that run under it show.
	NoTelemetry bool
}

func (sel Selector) String() string {
	str := sel.Field
	if len(sel.Args) > 0 {
		str += "("
		for i, arg := range sel.Args {
			if i > 0 {
				str += ", "
			}
			str += arg.String()
		}
		str += ")"
	}
	if sel.Nth != 0 {
		str += fmt.Sprintf("[%d]", sel.Nth)
	}
	return str
}

type Inputs []NamedInput

func (args Inputs) Lookup(name string) (Input, bool) {
	for _, arg := range args {
		if arg.Name == name {
			return arg.Value, true
		}
	}
	return nil, false
}

type NamedInput struct {
	Name  string
	Value Input
}

func (arg NamedInput) String() string {
	return fmt.Sprintf("%s: %v", arg.Name, arg.Value.ToLiteral().ToAST())
}

type DecoderFunc func(any) (Input, error)

var _ InputDecoder = DecoderFunc(nil)

func (f DecoderFunc) DecodeInput(val any) (Input, error) {
	return f(val)
}

type InputObject[T Type] struct {
	Value  T
	fields []inputObjectField
}

var _ Input = InputObject[Type]{} // TODO

func (InputObject[T]) Type() *ast.Type {
	var zero T
	return &ast.Type{
		NamedType: zero.TypeName(),
		NonNull:   true,
	}
}

func (InputObject[T]) Decoder() InputDecoder {
	return DecoderFunc(func(val any) (Input, error) {
		vals, ok := val.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("expected map[string]any, got %T", val)
		}
		var obj T
		fields, err := setInputObjectFields(&obj, vals)
		if err != nil {
			return nil, err
		}
		return InputObject[T]{
			Value:  obj,
			fields: fields,
		}, nil
	})
}

type inputObjectField struct {
	name  string
	value Input
}

func (input InputObject[T]) resultCallInputObjectFields() []inputObjectField {
	return input.fields
}

func setInputObjectFields(obj any, vals map[string]any) ([]inputObjectField, error) {
	objT := reflect.TypeOf(obj).Elem()
	objV := reflect.ValueOf(obj)
	if objT.Kind() != reflect.Struct {
		// TODO handle pointer?
		return nil, fmt.Errorf("object must be a struct, got %T", obj)
	}
	fields := make([]inputObjectField, 0, objT.NumField())
	for i := range objT.NumField() {
		fieldT := objT.Field(i)
		fieldV := objV.Elem().Field(i)
		name := fieldT.Tag.Get("name")
		if name == "" {
			name = strcase.ToLowerCamel(fieldT.Name)
		}
		if name == "-" {
			continue
		}
		fieldI := fieldV.Interface()
		if fieldT.Anonymous {
			// embedded struct
			val := reflect.New(fieldT.Type)
			embeddedFields, err := setInputObjectFields(val.Interface(), vals)
			if err != nil {
				return nil, err
			}
			fieldV.Set(val.Elem())
			fields = append(fields, embeddedFields...)
			continue
		}
		zeroInput, err := builtinOrInput(fieldI)
		if err != nil {
			return nil, fmt.Errorf("arg %q: %w", fieldT.Name, err)
		}
		var input Input
		if val, ok := vals[name]; ok {
			var err error
			input, err = zeroInput.Decoder().DecodeInput(val)
			if err != nil {
				return nil, err
			}
		} else if inputDefStr, hasDefault := fieldT.Tag.Lookup("default"); hasDefault {
			var err error
			input, err = zeroInput.Decoder().DecodeInput(inputDefStr)
			if err != nil {
				return nil, fmt.Errorf("convert default value for arg %s: %w", name, err)
			}
		} else if zeroInput.Type().NonNull {
			return nil, fmt.Errorf("missing required input field %q", name)
		}
		if input != nil { // will be nil for optional fields
			if err := assign(fieldV, input); err != nil {
				return nil, fmt.Errorf("assign input object %q as %+v (%T): %w", fieldT.Name, input, input, err)
			}
			fields = append(fields, inputObjectField{name: name, value: input})
		}
	}
	return fields, nil
}

// assignInputObjectFields fills the struct obj points at from the inputs a decode
// kept for it, by the rules setInputObjectFields gave each field: the name it has
// in the schema, an embedded struct's fields as its own, and the field a call left
// out left as it is. It is how the value of a decoded object is made again from
// inputs that have been copied.
func assignInputObjectFields(obj any, fields []inputObjectField) error {
	objT := reflect.TypeOf(obj).Elem()
	if objT.Kind() != reflect.Struct {
		return fmt.Errorf("object must be a struct, got %T", obj)
	}
	byName := make(map[string]Input, len(fields))
	for _, field := range fields {
		byName[field.name] = field.value
	}
	return assignStructFields(objT, reflect.ValueOf(obj).Elem(), byName)
}

func assignStructFields(objT reflect.Type, objV reflect.Value, byName map[string]Input) error {
	for i := range objT.NumField() {
		fieldT := objT.Field(i)
		fieldV := objV.Field(i)
		name := fieldT.Tag.Get("name")
		if name == "" {
			name = strcase.ToLowerCamel(fieldT.Name)
		}
		if name == "-" {
			continue
		}
		if fieldT.Anonymous {
			embedded := reflect.New(fieldT.Type)
			if err := assignStructFields(fieldT.Type, embedded.Elem(), byName); err != nil {
				return err
			}
			fieldV.Set(embedded.Elem())
			continue
		}
		if input, ok := byName[name]; ok {
			if err := assign(fieldV, input); err != nil {
				return fmt.Errorf("assign input object %q as %+v (%T): %w", fieldT.Name, input, input, err)
			}
		}
	}
	return nil
}

func (input InputObject[T]) ToLiteral() call.Literal {
	if input.fields == nil {
		panic(fmt.Errorf("input object %T is missing decoded fields", input.Value))
	}
	args := make([]*call.Argument, 0, len(input.fields))
	for _, field := range input.fields {
		args = append(args, call.NewArgument(field.name, field.value.ToLiteral(), false))
	}
	return call.NewLiteralObject(args...)
}

// possibleFragmentSpreadsRule is a replacement for gqlparser's
// PossibleFragmentSpreadsRule that handles interface-implements-interface
// per the GraphQL spec (September 2025, §5.5.2.3).
//
// The default rule only checks possibleTypes overlap. When an interface
// has no concrete implementors in the current schema view (common with
// module-scoped schemas), the overlap is empty and the rule rejects
// valid spreads like `... on CustomIface` inside `node(id:)`.
//
// Per the spec, `... on A` is valid in a `B` context when interface A
// declares `implements B`, because any future concrete type implementing
// A must also implement B.
func possibleFragmentSpreadsRule(observers *validatorcore.Events, addError validatorcore.AddErrFunc) {
	validate := func(walker *validatorcore.Walker, parentDef *ast.Definition, fragmentName string, emitError func()) {
		if parentDef == nil {
			return
		}

		fragmentDef := walker.Schema.Types[fragmentName]
		if fragmentDef == nil || !fragmentDef.IsCompositeType() {
			return
		}

		// Per the spec: if the fragment type is an interface that
		// implements the parent interface, the spread is always valid.
		if parentDef.Kind == ast.Interface && fragmentDef.Kind == ast.Interface {
			for _, iface := range fragmentDef.Interfaces {
				if iface == parentDef.Name {
					return
				}
			}
		}

		// Fall back to the standard possibleTypes overlap check.
		var parentDefs []*ast.Definition
		switch parentDef.Kind {
		case ast.Object:
			parentDefs = []*ast.Definition{parentDef}
		case ast.Interface, ast.Union:
			parentDefs = walker.Schema.GetPossibleTypes(parentDef)
		default:
			return
		}

		fragmentDefs := walker.Schema.GetPossibleTypes(fragmentDef)
		for _, fd := range fragmentDefs {
			for _, pd := range parentDefs {
				if pd.Name == fd.Name {
					return
				}
			}
		}

		emitError()
	}

	observers.OnInlineFragment(func(walker *validatorcore.Walker, inlineFragment *ast.InlineFragment) {
		validate(walker, inlineFragment.ObjectDefinition, inlineFragment.TypeCondition, func() {
			addError(
				validatorcore.Message(
					`Fragment cannot be spread here as objects of type "%s" can never be of type "%s".`,
					inlineFragment.ObjectDefinition.Name,
					inlineFragment.TypeCondition,
				),
				validatorcore.At(inlineFragment.Position),
			)
		})
	})

	observers.OnFragmentSpread(func(walker *validatorcore.Walker, fragmentSpread *ast.FragmentSpread) {
		if fragmentSpread.Definition == nil {
			return
		}
		validate(
			walker,
			fragmentSpread.ObjectDefinition,
			fragmentSpread.Definition.TypeCondition,
			func() {
				addError(
					validatorcore.Message(
						`Fragment "%s" cannot be spread here as objects of type "%s" can never be of type "%s".`,
						fragmentSpread.Name,
						fragmentSpread.ObjectDefinition.Name,
						fragmentSpread.Definition.TypeCondition,
					),
					validatorcore.At(fragmentSpread.Position),
				)
			},
		)
	})
}
