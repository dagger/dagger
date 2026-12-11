package core

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
	"go.opentelemetry.io/otel/trace"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
)

type Function struct {
	// Name is the standardized name of the function (lowerCamelCase), as used for the resolver in the graphql schema
	Name        string `field:"true" doc:"The name of the function." doNotCache:"simple field selection"`
	Description string `field:"true" doc:"A doc string for the function, if any." doNotCache:"simple field selection"`
	Args        dagql.ObjectResultArray[*FunctionArg]
	ReturnType  dagql.ObjectResult[*TypeDef]
	Deprecated  *string `field:"true" doc:"The reason this function is deprecated, if any."`

	SourceMap dagql.Nullable[dagql.ObjectResult[*SourceMap]] `field:"true" doc:"The location of this function declaration."`

	// SourceModuleName is set when the function is provided by a module (e.g. a module
	// constructor or auto-alias on the Query root). Empty for core API functions.
	SourceModuleName string `field:"true" doc:"If this function is provided by a module, the name of the module. Unset otherwise." doNotCache:"simple field selection"`

	// Below are not in public API
	CachePolicy     FunctionCachePolicy
	CacheTTLSeconds dagql.Nullable[dagql.Int]

	// IsCheck indicates whether this function is a check
	IsCheck bool

	// AuthoredReturnType is the SDK's return type for a projected field.
	AuthoredReturnType dagql.ObjectResult[*TypeDef]

	// IsGenerator indicates whether this function is a generator
	IsGenerator bool

	// IsUp indicates whether this function returns a service to be started with `dagger start`
	IsUp bool

	// IsAgent indicates whether this function is a source of expertise (base: LLM!): LLM!
	IsAgent bool

	// OriginalName of the parent object
	ParentOriginalName string

	// The original name of the function as provided by the SDK that defined it, used
	// when invoking the SDK so it doesn't need to think as hard about case conversions
	OriginalName string
}

var _ dagql.PersistedObject = (*Function)(nil)
var _ dagql.PersistedObjectDecoder = (*Function)(nil)
var _ dagql.HasDependencyResults = (*Function)(nil)

// NewFunction creates a function, normalizing its name with the latest
// naming rules. Module typedefs use (Namer).NewFunction, with the rules of
// the module's engine version.
func NewFunction(name string, returnType dagql.ObjectResult[*TypeDef]) *Function {
	return LatestNamer.NewFunction(name, returnType)
}

// NewFunction creates a function, normalizing its name with n.
func (n Namer) NewFunction(name string, returnType dagql.ObjectResult[*TypeDef]) *Function {
	return &Function{
		Name:         n.FieldName(name),
		ReturnType:   returnType,
		OriginalName: name,
	}
}

func (*Function) Type() *ast.Type {
	return &ast.Type{
		NamedType: "Function",
		NonNull:   true,
	}
}

func (*Function) TypeDescription() string {
	return dagql.FormatDescription(
		`Function represents a resolver provided by a Module.`,
		`A function always evaluates against a parent object and is given a set of named arguments.`,
	)
}

func (fn *Function) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if fn == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted function: nil function")
	}
	payload, err := encodePersistedFunction(enc, fn)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*Function) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedFunction
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted function payload: %w", err)
	}
	return decodePersistedFunction(ctx, dec, &persisted)
}

func (fn *Function) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if fn == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, 2+len(fn.Args))

	if fn.ReturnType.Self() != nil {
		attached, err := attach(fn.ReturnType)
		if err != nil {
			return nil, fmt.Errorf("attach function return type: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*TypeDef])
		if !ok {
			return nil, fmt.Errorf("attach function return type: unexpected result %T", attached)
		}
		fn.ReturnType = typed
		owned = append(owned, typed)
	}
	if fn.AuthoredReturnType.Self() != nil {
		attached, err := attach(fn.AuthoredReturnType)
		if err != nil {
			return nil, fmt.Errorf("attach authored return type: %w", err)
		}
		fn.AuthoredReturnType = attached.(dagql.ObjectResult[*TypeDef])
		owned = append(owned, attached)
	}
	if fn.SourceMap.Valid && fn.SourceMap.Value.Self() != nil {
		attached, err := attach(fn.SourceMap.Value)
		if err != nil {
			return nil, fmt.Errorf("attach function source map: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*SourceMap])
		if !ok {
			return nil, fmt.Errorf("attach function source map: unexpected result %T", attached)
		}
		fn.SourceMap = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	for i, arg := range fn.Args {
		if arg.Self() == nil {
			continue
		}
		attached, err := attach(arg)
		if err != nil {
			return nil, fmt.Errorf("attach function arg %d: %w", i, err)
		}
		typed, ok := attached.(dagql.ObjectResult[*FunctionArg])
		if !ok {
			return nil, fmt.Errorf("attach function arg %d: unexpected result %T", i, attached)
		}
		fn.Args[i] = typed
		owned = append(owned, typed)
	}

	return owned, nil
}

func (fn Function) Clone() *Function {
	cp := fn
	cp.Args = append(dagql.ObjectResultArray[*FunctionArg](nil), fn.Args...)
	return &cp
}

// Directives returns the GraphQL directives that should be applied to this function.
func (fn *Function) Directives() []*ast.Directive {
	var directives []*ast.Directive
	if fn.IsCheck {
		directives = append(directives, &ast.Directive{
			Name: "check",
		})
	}
	if fn.IsGenerator {
		directives = append(directives, &ast.Directive{Name: "generate"})
	}
	if fn.IsUp {
		directives = append(directives, &ast.Directive{
			Name: "up",
		})
	}
	if fn.IsAgent {
		directives = append(directives, &ast.Directive{
			Name: "agent",
		})
	}
	hasNonDefaultCachePolicy := (fn.CachePolicy != "" && fn.CachePolicy != FunctionCachePolicyDefault)
	if hasNonDefaultCachePolicy || fn.CacheTTLSeconds.Valid {
		dir := &ast.Directive{
			Name: "cache",
		}
		if hasNonDefaultCachePolicy {
			dir.Arguments = append(dir.Arguments, &ast.Argument{
				Name: "policy",
				Value: &ast.Value{
					Kind: ast.EnumValue,
					Raw:  string(fn.CachePolicy),
				},
			})
		}
		if fn.CacheTTLSeconds.Valid {
			ttl := time.Duration(fn.CacheTTLSeconds.Value.Int64()) * time.Second
			dir.Arguments = append(dir.Arguments, &ast.Argument{
				Name: "ttl",
				Value: &ast.Value{
					Kind: ast.StringValue,
					Raw:  ttl.String(),
				},
			})
		}
		directives = append(directives, dir)
	}
	return directives
}

// FieldSpec converts a Function into a GraphQL field specification for inclusion in a GraphQL schema.
// This method is called during schema generation when building the GraphQL API representation of module functions.
// It transforms the Function's metadata (name, description, arguments, return type) into the dagql.FieldSpec format
// that the GraphQL engine can understand and expose as queryable fields.
//
// The conversion process includes:
// - Converting function arguments to GraphQL input specifications with proper typing
// - Handling default values for arguments by JSON decoding and type validation
// - Adding source map directives for debugging/IDE support
// - Resolving module types through the provided Module context
//
// This is typically called during module loading/registration when the Dagger engine builds
// the complete GraphQL schema that clients will query against.
func (fn *Function) FieldSpec(ctx context.Context, mod Mod) (dagql.FieldSpec, error) {
	spec := dagql.FieldSpec{
		Name:             fn.Name,
		Description:      formatGqlDescription(fn.Description),
		Type:             fn.ReturnType.Self().ToTyped(),
		DeprecatedReason: fn.Deprecated,
	}
	module, moduleProvider, err := mod.FieldModule()
	if err != nil {
		return spec, fmt.Errorf("failed to resolve module provenance for function %q: %w", fn.Name, err)
	}
	spec.Module = module
	spec.ModuleProvider = moduleProvider
	if fn.SourceMap.Valid && fn.SourceMap.Value.Self() != nil {
		spec.Directives = append(spec.Directives, fn.SourceMap.Value.Self().TypeDirective())
	}
	spec.Directives = append(spec.Directives, fn.Directives()...)
	for _, arg := range fn.Args {
		argSelf := arg.Self()
		argTypeDef, err := canonicalFunctionArgType(ctx, mod, argSelf.TypeDef)
		if err != nil {
			return spec, fmt.Errorf("failed to resolve canonical typedef for arg %q: %w", argSelf.Name, err)
		}
		input := argTypeDef.ToInput()
		var defaultVal dagql.Input
		if argSelf.DefaultValue != nil {
			var val any
			dec := json.NewDecoder(bytes.NewReader(argSelf.DefaultValue.Bytes()))
			dec.UseNumber()
			if err := dec.Decode(&val); err != nil {
				return spec, fmt.Errorf("failed to decode default value for arg %q: %w", argSelf.Name, err)
			}

			var err error
			defaultVal, err = input.Decoder().DecodeInput(val)
			if err != nil {
				return spec, fmt.Errorf("failed to decode dagql default value for arg %q: %w", argSelf.Name, err)
			}
		}

		argSpec := dagql.InputSpec{
			Name:             argSelf.Name,
			Description:      formatGqlDescription(argSelf.Description),
			Type:             input,
			Default:          defaultVal,
			DeprecatedReason: argSelf.Deprecated,
			Directives:       argTypeDef.expectedTypeDirectives(),
		}
		if argSelf.SourceMap.Valid && argSelf.SourceMap.Value.Self() != nil {
			argSpec.Directives = append(argSpec.Directives, argSelf.SourceMap.Value.Self().TypeDirective())
		}
		argSpec.Directives = append(argSpec.Directives, argSelf.Directives()...)

		spec.Args.Add(argSpec)
	}

	cachePolicy := fn.CachePolicy
	if cachePolicy == "" {
		cachePolicy = FunctionCachePolicyDefault
	}
	if modInst := mod.ModuleResult(); modInst.Self() != nil {
		cachePolicy = fn.derivedCachePolicy(modInst.Self())
	}
	spec.IsPersistable = true
	switch cachePolicy {
	case FunctionCachePolicyNever:
		spec.IsPersistable = false
		spec.Reevaluate = true

	case FunctionCachePolicyPerSession:
		spec.IsPersistable = false

	case FunctionCachePolicyDefault:
		// Without a declared TTL, the result doesn't expire: it is kept until
		// the engine prunes it for space.
		if fn.CacheTTLSeconds.Valid {
			spec.TTL = fn.CacheTTLSeconds.Value.Int64()
		}
	}

	return spec, nil
}

func (fn *Function) derivedCachePolicy(mod *Module) FunctionCachePolicy {
	cachePolicy := fn.CachePolicy
	if cachePolicy == "" {
		cachePolicy = FunctionCachePolicyDefault
	}
	if cachePolicy == FunctionCachePolicyDefault && mod.DisableDefaultFunctionCaching {
		// older modules that explicitly disable the new default function caching should
		// fallback to the old caching behavior (per-session)
		cachePolicy = FunctionCachePolicyPerSession
	}

	return cachePolicy
}

func (fn *Function) WithDescription(desc string) *Function {
	fn = fn.Clone()
	fn.Description = strings.TrimSpace(desc)
	return fn
}

func (fn *Function) WithDeprecated(reason *string) *Function {
	fn = fn.Clone()
	fn.Deprecated = reason
	return fn
}

func (fn *Function) WithCheck() *Function {
	fn = fn.Clone()
	fn.IsCheck = true
	return fn
}

func (fn *Function) WithGenerator() *Function {
	fn = fn.Clone()
	fn.IsGenerator = true
	return fn
}

func (fn *Function) WithUp() *Function {
	fn = fn.Clone()
	fn.IsUp = true
	return fn
}

func (fn *Function) WithAgent() *Function {
	fn = fn.Clone()
	fn.IsAgent = true
	return fn
}

func (fn *Function) WithArg(arg dagql.ObjectResult[*FunctionArg]) *Function {
	fn = fn.Clone()
	for i, existing := range fn.Args {
		existingSelf := existing.Self()
		argSelf := arg.Self()
		if existingSelf == nil || argSelf == nil {
			continue
		}
		switch {
		case existingSelf.OriginalName != "" && argSelf.OriginalName != "" && existingSelf.OriginalName == argSelf.OriginalName:
			fn.Args[i] = arg
			return fn
		case existingSelf.Name == argSelf.Name:
			fn.Args[i] = arg
			return fn
		}
	}
	fn.Args = append(fn.Args, arg)
	return fn
}

const GeneratorProjectionVersion = "v1.0.0-beta.33"

func (fn *Function) ProjectionVersion() string {
	if fn.IsGenerator {
		return GeneratorProjectionVersion
	}
	return "v1.0.0-0"
}

func (fn *Function) ReturnTypeForView(view call.View) dagql.ObjectResult[*TypeDef] {
	if fn.AuthoredReturnType.Self() != nil && BeforeVersion(fn.ProjectionVersion()).Contains(view) {
		return fn.AuthoredReturnType
	}
	return fn.ReturnType
}

func (fn *Function) WithReturnType(returnType dagql.ObjectResult[*TypeDef]) *Function {
	fn = fn.Clone()
	if fn.AuthoredReturnType.Self() == nil && (fn.IsCheck && returnType.Self().ToType().Name() == "Check" || fn.IsGenerator && returnType.Self().ToType().Name() == "Generator") {
		fn.AuthoredReturnType = fn.ReturnType
	}
	fn.ReturnType = returnType
	return fn
}

func (fn *Function) WithSourceMap(sourceMap dagql.ObjectResult[*SourceMap]) *Function {
	if sourceMap.Self() == nil {
		return fn
	}
	fn = fn.Clone()
	fn.SourceMap = dagql.NonNull(sourceMap)
	return fn
}

func (fn *Function) IsSubtypeOf(otherFn *Function, view call.View) bool {
	if fn == nil || otherFn == nil {
		return false
	}

	// check return type
	if !fn.ReturnTypeForView(view).Self().IsSubtypeOf(otherFn.ReturnTypeForView(view).Self(), view) {
		return false
	}

	// check args
	for i, otherFnArgRes := range otherFn.Args {
		/* TODO: with more effort could probably relax and allow:
		* arg names to not match (only types really matter in theory)
		* mismatches in optional (provided defaults exist, etc.)
		* fewer args in interface fn than object fn (as long as the ones that exist match)
		 */

		if i >= len(fn.Args) {
			return false
		}
		fnArg := fn.Args[i].Self()
		otherFnArg := otherFnArgRes.Self()

		if fnArg.Name != otherFnArg.Name {
			return false
		}

		if fnArg.TypeDef.Self().Optional != otherFnArg.TypeDef.Self().Optional {
			return false
		}

		// We want to be contravariant on arg matching types. So if fnArg asks for a Cat, then
		// we can't invoke it with any Animal since it requested a cat specifically.
		// However, if the fnArg asks for an Animal, we can provide a Cat because that's a subtype of Animal.
		// Thus, we check that the otherFnArg is a subtype of the fnArg (inverse of the covariant matching done
		// on function *return* types above).
		if !otherFnArg.TypeDef.Self().IsSubtypeOf(fnArg.TypeDef.Self(), view) {
			return false
		}
	}

	return true
}

func (fn *Function) LookupArg(nameAnyCase string) (dagql.ObjectResult[*FunctionArg], bool) {
	for _, arg := range fn.Args {
		if strings.EqualFold(arg.Self().Name, nameAnyCase) {
			return arg, true
		}
	}
	return dagql.ObjectResult[*FunctionArg]{}, false
}

// NewFunctionArg creates a function argument, normalizing its name with the
// latest naming rules. Module typedefs use (Namer).NewFunctionArg.
func NewFunctionArg(name string, typeDef dagql.ObjectResult[*TypeDef], desc string, defaultValue JSON, defaultPath string, defaultAddress string, ignore []string, deprecated *string) *FunctionArg {
	return LatestNamer.NewFunctionArg(name, typeDef, desc, defaultValue, defaultPath, defaultAddress, ignore, deprecated)
}

// NewFunctionArg creates a function argument, normalizing its name with n.
func (n Namer) NewFunctionArg(name string, typeDef dagql.ObjectResult[*TypeDef], desc string, defaultValue JSON, defaultPath string, defaultAddress string, ignore []string, deprecated *string) *FunctionArg {
	return &FunctionArg{
		Name:           n.ArgName(name),
		Description:    desc,
		TypeDef:        typeDef,
		DefaultValue:   defaultValue,
		DefaultPath:    defaultPath,
		DefaultAddress: defaultAddress,
		Ignore:         ignore,
		Deprecated:     deprecated,
		OriginalName:   name,
	}
}

type FunctionCachePolicy string

var FunctionCachePolicyEnum = dagql.NewEnum[FunctionCachePolicy]()

// From engine.IdentifierCasingVersion on, the members are DEFAULT,
// PER_SESSION and NEVER, the spelling of the values. Earlier views have
// Default, PerSession and Never instead, aliases of them (AliasViewPrimary);
// no view has both. Either spelling decodes to the same value in every view.
// Values recorded before the rename (in persisted typedefs) are normalized
// when decoded (UnmarshalJSON).
var (
	FunctionCachePolicyDefault    = FunctionCachePolicyEnum.RegisterView("DEFAULT", CasedNamesView)
	_                             = FunctionCachePolicyEnum.AliasViewPrimary("Default", FunctionCachePolicyDefault, LegacyNamesView)
	FunctionCachePolicyPerSession = FunctionCachePolicyEnum.RegisterView("PER_SESSION", CasedNamesView)
	_                             = FunctionCachePolicyEnum.AliasViewPrimary("PerSession", FunctionCachePolicyPerSession, LegacyNamesView)
	FunctionCachePolicyNever      = FunctionCachePolicyEnum.RegisterView("NEVER", CasedNamesView)
	_                             = FunctionCachePolicyEnum.AliasViewPrimary("Never", FunctionCachePolicyNever, LegacyNamesView)
)

// UnmarshalJSON decodes either spelling of a policy to its value, so values
// recorded with the old spelling (Never, in persisted typedefs) still compare
// equal to the members.
func (proto *FunctionCachePolicy) UnmarshalJSON(data []byte) error {
	return unmarshalEnumJSON(data, FunctionCachePolicyEnum, proto)
}

func (proto FunctionCachePolicy) Type() *ast.Type {
	return &ast.Type{
		NamedType: "FunctionCachePolicy",
		NonNull:   true,
	}
}

func (proto FunctionCachePolicy) TypeDescription() string {
	return "The behavior configured for function result caching."
}

func (proto FunctionCachePolicy) Decoder() dagql.InputDecoder {
	return FunctionCachePolicyEnum
}

func (proto FunctionCachePolicy) ToLiteral() call.Literal {
	return FunctionCachePolicyEnum.Literal(proto)
}

func (proto FunctionCachePolicy) ViewLiteral(view call.View) call.Literal {
	return FunctionCachePolicyEnum.ViewLiteral(proto, view)
}

type FunctionArg struct {
	// Name is the standardized name of the argument (lowerCamelCase), as used for the resolver in the graphql schema
	Name           string                                         `field:"true" doc:"The name of the argument in lowerCamelCase format." doNotCache:"simple field selection"`
	Description    string                                         `field:"true" doc:"A doc string for the argument, if any." doNotCache:"simple field selection"`
	SourceMap      dagql.Nullable[dagql.ObjectResult[*SourceMap]] `field:"true" doc:"The location of this arg declaration."`
	TypeDef        dagql.ObjectResult[*TypeDef]
	DefaultValue   JSON     `field:"true" doc:"A default value to use for this argument when not explicitly set by the caller, if any." doNotCache:"simple field selection"`
	DefaultPath    string   `field:"true" doc:"Only applies to arguments of type File or Directory. If the argument is not set, load it from the given path in the context directory" doNotCache:"simple field selection"`
	DefaultAddress string   `field:"true" doc:"Only applies to arguments of type Container. If the argument is not set, load it from the given address (e.g. alpine:latest)" doNotCache:"simple field selection"`
	Ignore         []string `field:"true" doc:"Only applies to arguments of type Directory. The ignore patterns are applied to the input directory, and matching entries are filtered out, in a cache-efficient manner." doNotCache:"simple field selection"`
	Deprecated     *string  `field:"true" doc:"The reason this function is deprecated, if any."`

	// Below are not in public API

	// The original name of the argument as provided by the SDK that defined it.
	OriginalName string

	// Batch marks a check's argument of an enclosing collection that is left
	// out of what identifies the check's run (@batch).
	Batch bool
}

var _ dagql.PersistedObject = (*FunctionArg)(nil)
var _ dagql.PersistedObjectDecoder = (*FunctionArg)(nil)
var _ dagql.HasDependencyResults = (*FunctionArg)(nil)

//nolint:dupl // symmetric with FieldTypeDef.AttachDependencyResults; each typedef kind walks its own fields
func (arg *FunctionArg) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if arg == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, 2)

	if arg.TypeDef.Self() != nil {
		attached, err := attach(arg.TypeDef)
		if err != nil {
			return nil, fmt.Errorf("attach function arg type def: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*TypeDef])
		if !ok {
			return nil, fmt.Errorf("attach function arg type def: unexpected result %T", attached)
		}
		arg.TypeDef = typed
		owned = append(owned, typed)
	}
	if arg.SourceMap.Valid && arg.SourceMap.Value.Self() != nil {
		attached, err := attach(arg.SourceMap.Value)
		if err != nil {
			return nil, fmt.Errorf("attach function arg source map: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*SourceMap])
		if !ok {
			return nil, fmt.Errorf("attach function arg source map: unexpected result %T", attached)
		}
		arg.SourceMap = dagql.NonNull(typed)
		owned = append(owned, typed)
	}

	return owned, nil
}

func (arg FunctionArg) Clone() *FunctionArg {
	cp := arg
	// NB(vito): don't bother copying DefaultValue, it's already 'any' so it's
	// hard to imagine anything actually mutating it at runtime vs. replacing it
	// wholesale.
	return &cp
}

func (arg *FunctionArg) WithTypeDef(typeDef dagql.ObjectResult[*TypeDef]) *FunctionArg {
	arg = arg.Clone()
	arg.TypeDef = typeDef
	return arg
}

func (arg *FunctionArg) WithSourceMap(sourceMap dagql.ObjectResult[*SourceMap]) *FunctionArg {
	if sourceMap.Self() == nil {
		return arg
	}
	arg = arg.Clone()
	arg.SourceMap = dagql.NonNull(sourceMap)
	return arg
}

func (arg *FunctionArg) WithDefaultValue(defaultValue JSON) *FunctionArg {
	if bytes.Equal(arg.DefaultValue.Bytes(), defaultValue.Bytes()) {
		return arg
	}
	arg = arg.Clone()
	arg.DefaultValue = defaultValue
	return arg
}

func (arg *FunctionArg) WithDefaultPath(defaultPath string) *FunctionArg {
	if arg.DefaultPath == defaultPath {
		return arg
	}
	arg = arg.Clone()
	arg.DefaultPath = defaultPath
	return arg
}

func (arg *FunctionArg) WithDefaultAddress(defaultAddress string) *FunctionArg {
	if arg.DefaultAddress == defaultAddress {
		return arg
	}
	arg = arg.Clone()
	arg.DefaultAddress = defaultAddress
	return arg
}

func (arg *FunctionArg) WithIgnore(ignore []string) *FunctionArg {
	if len(arg.Ignore) == len(ignore) {
		same := true
		for i := range ignore {
			if arg.Ignore[i] != ignore[i] {
				same = false
				break
			}
		}
		if same {
			return arg
		}
	}
	arg = arg.Clone()
	arg.Ignore = append([]string(nil), ignore...)
	return arg
}

// Type returns the GraphQL FunctionArg! type.
func (*FunctionArg) Type() *ast.Type {
	return &ast.Type{
		NamedType: "FunctionArg",
		NonNull:   true,
	}
}

func (*FunctionArg) TypeDescription() string {
	return dagql.FormatDescription(
		`An argument accepted by a function.`,
		`This is a specification for an argument at function definition time, not
		an argument passed at function call time.`)
}

func (arg *FunctionArg) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if arg == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted function arg: nil function arg")
	}
	payload, err := encodePersistedFunctionArg(enc, arg)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*FunctionArg) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedFunctionArg
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted function arg payload: %w", err)
	}
	return decodePersistedFunctionArg(ctx, dec, &persisted)
}

func (arg *FunctionArg) isContextual() bool {
	return arg.DefaultPath != "" || arg.DefaultAddress != ""
}

// IsWorkspace returns true if the argument is of type Workspace.
//
// Either way it is supplied by the engine rather than the caller (see
// argRequired); the declaration only decides how. An optional one is filled by
// dagql's injection hook, while a required one has to be on the selector before
// the call, since preselect rejects a missing non-null argument before that
// hook runs.
func (arg *FunctionArg) IsWorkspace() bool {
	return arg.isCoreObjectType("Workspace")
}

func (arg *FunctionArg) isCoreObjectType(name string) bool {
	typeDef := arg.TypeDef.Self()
	if typeDef == nil || typeDef.Kind != TypeDefKindObject || !typeDef.AsObject.Valid {
		return false
	}
	obj := typeDef.AsObject.Value.Self()
	return obj != nil && obj.Name == name &&
		// Functions can't currently accept types from other modules, but be
		// explicit anyway.
		obj.SourceModuleName == ""
}

func (arg FunctionArg) Directives() []*ast.Directive {
	var directives []*ast.Directive
	if arg.Batch {
		directives = append(directives, &ast.Directive{Name: "batch"})
	}
	if arg.DefaultPath != "" {
		directives = append(directives, &ast.Directive{
			Name: "defaultPath",
			Arguments: ast.ArgumentList{
				{
					Name: "path",
					Value: &ast.Value{
						Kind: ast.StringValue,
						Raw:  arg.DefaultPath,
					},
				},
			},
		})
	}
	if arg.DefaultAddress != "" {
		directives = append(directives, &ast.Directive{
			Name: "defaultAddress",
			Arguments: ast.ArgumentList{
				{
					Name: "address",
					Value: &ast.Value{
						Kind: ast.StringValue,
						Raw:  arg.DefaultAddress,
					},
				},
			},
		})
	}
	if len(arg.Ignore) > 0 {
		var children ast.ChildValueList
		for _, ignore := range arg.Ignore {
			children = append(children, &ast.ChildValue{
				Value: &ast.Value{
					Kind: ast.StringValue,
					Raw:  ignore,
				},
			})
		}
		directives = append(directives, &ast.Directive{
			Name: "ignorePatterns",
			Arguments: ast.ArgumentList{
				&ast.Argument{
					Name: "patterns",
					Value: &ast.Value{
						Kind:     ast.ListValue,
						Children: children,
					},
				},
			},
		})
	}
	return directives
}

type TypeDef struct {
	Name        string      `field:"true" doc:"The canonical non-optional name of the type." doNotCache:"simple field selection"`
	Kind        TypeDefKind `field:"true" doc:"The kind of type this is (e.g. primitive, list, object)." doNotCache:"simple field selection"`
	Optional    bool        `field:"true" doc:"Whether this type can be set to null. Defaults to false." doNotCache:"simple field selection"`
	AsList      dagql.Nullable[dagql.ObjectResult[*ListTypeDef]]
	AsObject    dagql.Nullable[dagql.ObjectResult[*ObjectTypeDef]]
	AsInterface dagql.Nullable[dagql.ObjectResult[*InterfaceTypeDef]]
	AsInput     dagql.Nullable[dagql.ObjectResult[*InputTypeDef]]
	AsScalar    dagql.Nullable[dagql.ObjectResult[*ScalarTypeDef]]
	AsEnum      dagql.Nullable[dagql.ObjectResult[*EnumTypeDef]]
}

var _ dagql.PersistedObject = (*TypeDef)(nil)
var _ dagql.PersistedObjectDecoder = (*TypeDef)(nil)
var _ dagql.HasDependencyResults = (*TypeDef)(nil)

func (typeDef TypeDef) Clone() *TypeDef {
	cp := typeDef
	return &cp
}

func (typeDef *TypeDef) typeName() string {
	if typeDef == nil {
		return ""
	}
	switch typeDef.Kind {
	case TypeDefKindString:
		return "String"
	case TypeDefKindInteger:
		return "Int"
	case TypeDefKindFloat:
		return "Float"
	case TypeDefKindBoolean:
		return "Boolean"
	case TypeDefKindVoid:
		return "Void"
	case TypeDefKindScalar:
		if typeDef.AsScalar.Valid && typeDef.AsScalar.Value.Self() != nil {
			return typeDef.AsScalar.Value.Self().Name
		}
	case TypeDefKindEnum:
		if typeDef.AsEnum.Valid && typeDef.AsEnum.Value.Self() != nil {
			return typeDef.AsEnum.Value.Self().Name
		}
	case TypeDefKindInput:
		if typeDef.AsInput.Valid && typeDef.AsInput.Value.Self() != nil {
			return typeDef.AsInput.Value.Self().Name
		}
	case TypeDefKindObject:
		if typeDef.AsObject.Valid && typeDef.AsObject.Value.Self() != nil {
			return typeDef.AsObject.Value.Self().Name
		}
	case TypeDefKindInterface:
		if typeDef.AsInterface.Valid && typeDef.AsInterface.Value.Self() != nil {
			return typeDef.AsInterface.Value.Self().Name
		}
	case TypeDefKindList:
		if typeDef.AsList.Valid && typeDef.AsList.Value.Self() != nil {
			return "[" + typeDef.AsList.Value.Self().ElementTypeDef.Self().refTypeName() + "]"
		}
	}
	return ""
}

func (typeDef *TypeDef) refTypeName() string {
	name := typeDef.typeName()
	if name == "" {
		return ""
	}
	if typeDef != nil && typeDef.Optional {
		return name + "?"
	}
	return name
}

func (typeDef *TypeDef) syncName() *TypeDef {
	if typeDef != nil {
		typeDef.Name = typeDef.typeName()
	}
	return typeDef
}

func (*TypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "TypeDef",
		NonNull:   true,
	}
}

func (*TypeDef) TypeDescription() string {
	return "A definition of a parameter or return type in a Module."
}

func (typeDef *TypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if typeDef == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted type def: nil type def")
	}
	payload, err := encodePersistedTypeDef(enc, typeDef)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*TypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted type def payload: %w", err)
	}
	return decodePersistedTypeDef(ctx, dec, &persisted)
}

func (typeDef *TypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if typeDef == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, 6)

	if typeDef.AsList.Valid && typeDef.AsList.Value.Self() != nil {
		attached, err := attach(typeDef.AsList.Value)
		if err != nil {
			return nil, fmt.Errorf("attach typedef list: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*ListTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach typedef list: unexpected result %T", attached)
		}
		typeDef.AsList = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	if typeDef.AsObject.Valid && typeDef.AsObject.Value.Self() != nil {
		attached, err := attach(typeDef.AsObject.Value)
		if err != nil {
			return nil, fmt.Errorf("attach typedef object: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*ObjectTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach typedef object: unexpected result %T", attached)
		}
		typeDef.AsObject = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	if typeDef.AsInterface.Valid && typeDef.AsInterface.Value.Self() != nil {
		attached, err := attach(typeDef.AsInterface.Value)
		if err != nil {
			return nil, fmt.Errorf("attach typedef interface: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*InterfaceTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach typedef interface: unexpected result %T", attached)
		}
		typeDef.AsInterface = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	if typeDef.AsInput.Valid && typeDef.AsInput.Value.Self() != nil {
		attached, err := attach(typeDef.AsInput.Value)
		if err != nil {
			return nil, fmt.Errorf("attach typedef input: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*InputTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach typedef input: unexpected result %T", attached)
		}
		typeDef.AsInput = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	if typeDef.AsScalar.Valid && typeDef.AsScalar.Value.Self() != nil {
		attached, err := attach(typeDef.AsScalar.Value)
		if err != nil {
			return nil, fmt.Errorf("attach typedef scalar: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*ScalarTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach typedef scalar: unexpected result %T", attached)
		}
		typeDef.AsScalar = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	if typeDef.AsEnum.Valid && typeDef.AsEnum.Value.Self() != nil {
		attached, err := attach(typeDef.AsEnum.Value)
		if err != nil {
			return nil, fmt.Errorf("attach typedef enum: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*EnumTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach typedef enum: unexpected result %T", attached)
		}
		typeDef.AsEnum = dagql.NonNull(typed)
		owned = append(owned, typed)
	}

	return owned, nil
}

func (typeDef *TypeDef) ToTyped() dagql.Typed {
	var typed dagql.Typed
	switch typeDef.Kind {
	case TypeDefKindString:
		typed = dagql.String("")
	case TypeDefKindInteger:
		typed = dagql.Int(0)
	case TypeDefKindFloat:
		typed = dagql.Float(0)
	case TypeDefKindBoolean:
		typed = dagql.Boolean(false)
	case TypeDefKindScalar:
		typed = dagql.NewScalar[dagql.String](typeDef.AsScalar.Value.Self().Name, dagql.String(""))
	case TypeDefKindEnum:
		typed = &ModuleEnum{TypeDef: typeDef.AsEnum.Value.Self()}
	case TypeDefKindList:
		typed = dagql.DynamicArrayOutput{Elem: typeDef.AsList.Value.Self().ElementTypeDef.Self().ToTyped()}
	case TypeDefKindObject:
		typed = &ModuleObject{TypeDef: typeDef.AsObject.Value.Self()}
	case TypeDefKindInterface:
		typed = &interfaceTypedMarker{name: typeDef.AsInterface.Value.Self().Name}
	case TypeDefKindVoid:
		typed = Void{}
	case TypeDefKindInput:
		typed = typeDef.AsInput.Value.Self().ToInputObjectSpec()
	default:
		panic(fmt.Sprintf("unknown type kind: %s", typeDef.Kind))
	}
	if typeDef.Optional {
		typed = dagql.DynamicNullable{Elem: typed}
	}
	return typed
}

func (typeDef *TypeDef) expectedTypeDirectives() ast.DirectiveList {
	for typeDef.Kind == TypeDefKindList && typeDef.AsList.Valid {
		typeDef = typeDef.AsList.Value.Self().ElementTypeDef.Self()
	}
	switch {
	case typeDef.Kind == TypeDefKindObject && typeDef.AsObject.Valid:
		return ast.DirectiveList{dagql.ExpectedTypeDirective(typeDef.AsObject.Value.Self().Name)}
	case typeDef.Kind == TypeDefKindInterface && typeDef.AsInterface.Valid:
		return ast.DirectiveList{dagql.ExpectedTypeDirective(typeDef.AsInterface.Value.Self().Name)}
	default:
		return nil
	}
}

func (typeDef *TypeDef) ToInput() dagql.Input {
	var typed dagql.Input
	switch typeDef.Kind {
	case TypeDefKindString:
		typed = dagql.String("")
	case TypeDefKindInteger:
		typed = dagql.Int(0)
	case TypeDefKindFloat:
		typed = dagql.Float(0)
	case TypeDefKindBoolean:
		typed = dagql.Boolean(false)
	case TypeDefKindScalar:
		scalar := dagql.NewScalar[dagql.String](typeDef.AsScalar.Value.Self().Name, dagql.String(""))
		if scalar.Name == (Platform{}).TypeName() {
			typed = platformArgInput{scalar}
		} else {
			typed = scalar
		}
	case TypeDefKindEnum:
		typed = &dagql.EnumValueName{Enum: typeDef.AsEnum.Value.Self().Name}
	case TypeDefKindList:
		typed = dagql.DynamicArrayInput{
			Elem: typeDef.AsList.Value.Self().ElementTypeDef.Self().ToInput(),
		}
	case TypeDefKindObject:
		typed = dagql.AnyID{}
	case TypeDefKindInterface:
		typed = dagql.AnyID{}
	case TypeDefKindVoid:
		typed = Void{}
	default:
		panic(fmt.Sprintf("unknown type kind: %s", typeDef.Kind))
	}
	if typeDef.Optional {
		typed = dagql.DynamicOptional{Elem: typed}
	}
	return typed
}

// platformArgInput is a module function's Platform argument. Module
// arguments of core scalars travel as String scalars (CoreModScalar), and a
// String scalar's literal is the string as the caller spelled it, so it
// decodes the string as Platform does and keeps it normalized: each platform
// has one literal, and a call that takes one has one key.
type platformArgInput struct {
	dagql.Scalar[dagql.String]
}

func (in platformArgInput) Decoder() dagql.InputDecoder {
	return in
}

func (in platformArgInput) DecodeInput(val any) (dagql.Input, error) {
	decoded, err := in.Scalar.DecodeInput(val)
	if err != nil {
		return nil, err
	}
	plat, err := Platform{}.DecodeInput(string(decoded.(dagql.Scalar[dagql.String]).Value))
	if err != nil {
		return nil, err
	}
	return dagql.NewScalar[dagql.String](in.Name, dagql.String(plat.(Platform).Format())), nil
}

func (typeDef *TypeDef) ToType() *ast.Type {
	return typeDef.ToTyped().Type()
}

func (typeDef *TypeDef) Underlying() *TypeDef {
	switch typeDef.Kind {
	case TypeDefKindList:
		return typeDef.AsList.Value.Self().ElementTypeDef.Self().Underlying()
	default:
		return typeDef
	}
}

func (typeDef *TypeDef) WithKind(kind TypeDefKind) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Kind = kind
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithScalar(scalar dagql.ObjectResult[*ScalarTypeDef]) *TypeDef {
	typeDef = typeDef.WithKind(TypeDefKindScalar)
	typeDef.AsScalar = dagql.NonNull(scalar)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithScalarTypeDef(scalar dagql.ObjectResult[*ScalarTypeDef]) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Kind = TypeDefKindScalar
	typeDef.AsScalar = dagql.NonNull(scalar)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithListOf(list dagql.ObjectResult[*ListTypeDef]) *TypeDef {
	typeDef = typeDef.WithKind(TypeDefKindList)
	typeDef.AsList = dagql.NonNull(list)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithListTypeDef(list dagql.ObjectResult[*ListTypeDef]) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Kind = TypeDefKindList
	typeDef.AsList = dagql.NonNull(list)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithObject(obj dagql.ObjectResult[*ObjectTypeDef]) *TypeDef {
	typeDef = typeDef.WithKind(TypeDefKindObject)
	typeDef.AsObject = dagql.NonNull(obj)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithObjectTypeDef(obj dagql.ObjectResult[*ObjectTypeDef]) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Kind = TypeDefKindObject
	typeDef.AsObject = dagql.NonNull(obj)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithInterface(iface dagql.ObjectResult[*InterfaceTypeDef]) *TypeDef {
	typeDef = typeDef.WithKind(TypeDefKindInterface)
	typeDef.AsInterface = dagql.NonNull(iface)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithInterfaceTypeDef(iface dagql.ObjectResult[*InterfaceTypeDef]) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Kind = TypeDefKindInterface
	typeDef.AsInterface = dagql.NonNull(iface)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithInputTypeDef(input dagql.ObjectResult[*InputTypeDef]) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Kind = TypeDefKindInput
	typeDef.AsInput = dagql.NonNull(input)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithOptional(optional bool) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Optional = optional
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithEnum(enum dagql.ObjectResult[*EnumTypeDef]) *TypeDef {
	typeDef = typeDef.WithKind(TypeDefKindEnum)
	typeDef.AsEnum = dagql.NonNull(enum)
	return typeDef.syncName()
}

func (typeDef *TypeDef) WithEnumTypeDef(enum dagql.ObjectResult[*EnumTypeDef]) *TypeDef {
	typeDef = typeDef.Clone()
	typeDef.Kind = TypeDefKindEnum
	typeDef.AsEnum = dagql.NonNull(enum)
	return typeDef.syncName()
}

func (typeDef *TypeDef) IsSubtypeOf(otherDef *TypeDef, view call.View) bool {
	if typeDef == nil || otherDef == nil {
		return false
	}

	if typeDef.Optional != otherDef.Optional {
		return false
	}

	switch typeDef.Kind {
	case TypeDefKindString, TypeDefKindInteger, TypeDefKindFloat, TypeDefKindBoolean, TypeDefKindVoid:
		return typeDef.Kind == otherDef.Kind
	case TypeDefKindScalar:
		return typeDef.AsScalar.Value.Self().Name == otherDef.AsScalar.Value.Self().Name
	case TypeDefKindEnum:
		return typeDef.AsEnum.Value.Self().Name == otherDef.AsEnum.Value.Self().Name
	case TypeDefKindList:
		if otherDef.Kind != TypeDefKindList {
			return false
		}
		return typeDef.AsList.Value.Self().ElementTypeDef.Self().IsSubtypeOf(otherDef.AsList.Value.Self().ElementTypeDef.Self(), view)
	case TypeDefKindObject:
		switch otherDef.Kind {
		case TypeDefKindObject:
			// For now, assume that if the objects have the same name, they are the same object. This should be a safe assumption
			// within the context of a single, already-namedspace schema, but not safe if objects are compared across schemas
			return typeDef.AsObject.Value.Self().Name == otherDef.AsObject.Value.Self().Name
		case TypeDefKindInterface:
			return typeDef.AsObject.Value.Self().IsSubtypeOf(otherDef.AsInterface.Value.Self(), view)
		default:
			return false
		}
	case TypeDefKindInterface:
		if otherDef.Kind != TypeDefKindInterface {
			return false
		}
		return typeDef.AsInterface.Value.Self().IsSubtypeOf(otherDef.AsInterface.Value.Self(), view)
	default:
		return false
	}
}

type ObjectTypeDef struct {
	Collection *CollectionConfig

	// Name is the standardized name of the object (CamelCase), as used for the object in the graphql schema
	Name        string                                         `field:"true" doc:"The name of the object." doNotCache:"simple field selection"`
	Description string                                         `field:"true" doc:"The doc string for the object, if any." doNotCache:"simple field selection"`
	SourceMap   dagql.Nullable[dagql.ObjectResult[*SourceMap]] `field:"true" doc:"The location of this object declaration."`
	Fields      dagql.ObjectResultArray[*FieldTypeDef]
	Functions   dagql.ObjectResultArray[*Function]
	Constructor dagql.Nullable[dagql.ObjectResult[*Function]]
	Deprecated  *string `field:"true" doc:"The reason this enum member is deprecated, if any."`

	// SourceModuleName is currently only set when returning the TypeDef from the Objects field on Module
	SourceModuleName string `field:"true" doc:"If this ObjectTypeDef is associated with a Module, the name of the module. Unset otherwise." doNotCache:"simple field selection"`

	// Below are not in public API

	// The original name of the object as provided by the SDK that defined it, used
	// when invoking the SDK so it doesn't need to think as hard about case conversions
	OriginalName string

	// IsMainObject is true when this object is the primary (entry-point)
	// object of its source module, as determined by Module.MainObject().
	// Set by Module.TypeDefs() so downstream consumers don't need
	// name-matching heuristics.
	IsMainObject bool
}

func (obj ObjectTypeDef) functions() iter.Seq[*Function] {
	return func(yield func(*Function) bool) {
		if obj.Constructor.Valid && obj.Constructor.Value.Self() != nil {
			if !yield(obj.Constructor.Value.Self()) {
				return
			}
		}
		for _, objFn := range obj.Functions {
			if !yield(objFn.Self()) {
				return
			}
		}
	}
}

func (*ObjectTypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "ObjectTypeDef",
		NonNull:   true,
	}
}

func (*ObjectTypeDef) TypeDescription() string {
	return "A definition of a custom object defined in a Module."
}

var _ dagql.HasDependencyResults = (*ObjectTypeDef)(nil)

func (obj *ObjectTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if obj == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted object type def: nil object type def")
	}
	payload, err := encodePersistedObjectTypeDef(enc, obj)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*ObjectTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedObjectTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted object type def payload: %w", err)
	}
	return decodePersistedObjectTypeDef(ctx, dec, &persisted)
}

func (obj *ObjectTypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if obj == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, 2+len(obj.Fields)+len(obj.Functions))

	if obj.SourceMap.Valid && obj.SourceMap.Value.Self() != nil {
		attached, err := attach(obj.SourceMap.Value)
		if err != nil {
			return nil, fmt.Errorf("attach object typedef source map: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*SourceMap])
		if !ok {
			return nil, fmt.Errorf("attach object typedef source map: unexpected result %T", attached)
		}
		obj.SourceMap = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	for i, field := range obj.Fields {
		if field.Self() == nil {
			continue
		}
		attached, err := attach(field)
		if err != nil {
			return nil, fmt.Errorf("attach object typedef field %d: %w", i, err)
		}
		typed, ok := attached.(dagql.ObjectResult[*FieldTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach object typedef field %d: unexpected result %T", i, attached)
		}
		obj.Fields[i] = typed
		owned = append(owned, typed)
	}
	for i, fn := range obj.Functions {
		if fn.Self() == nil {
			continue
		}
		attached, err := attach(fn)
		if err != nil {
			return nil, fmt.Errorf("attach object typedef function %d: %w", i, err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Function])
		if !ok {
			return nil, fmt.Errorf("attach object typedef function %d: unexpected result %T", i, attached)
		}
		obj.Functions[i] = typed
		owned = append(owned, typed)
	}
	if obj.Constructor.Valid && obj.Constructor.Value.Self() != nil {
		attached, err := attach(obj.Constructor.Value)
		if err != nil {
			return nil, fmt.Errorf("attach object typedef constructor: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Function])
		if !ok {
			return nil, fmt.Errorf("attach object typedef constructor: unexpected result %T", attached)
		}
		obj.Constructor = dagql.NonNull(typed)
		owned = append(owned, typed)
	}

	return owned, nil
}

// NewObjectTypeDef creates an object typedef, normalizing its name with the
// latest naming rules. Module typedefs use (Namer).NewObjectTypeDef.
func NewObjectTypeDef(name, description string, deprecated *string) *ObjectTypeDef {
	return LatestNamer.NewObjectTypeDef(name, description, deprecated)
}

// NewObjectTypeDef creates an object typedef, normalizing its name with n.
func (n Namer) NewObjectTypeDef(name, description string, deprecated *string) *ObjectTypeDef {
	return &ObjectTypeDef{
		Name:         n.ObjectName(name),
		OriginalName: name,
		Description:  description,
		Deprecated:   deprecated,
	}
}

func (obj ObjectTypeDef) Clone() *ObjectTypeDef {
	cp := obj
	cp.Fields = append(dagql.ObjectResultArray[*FieldTypeDef](nil), obj.Fields...)
	cp.Functions = append(dagql.ObjectResultArray[*Function](nil), obj.Functions...)
	return &cp
}

func (obj *ObjectTypeDef) WithSourceMap(sourceMap dagql.ObjectResult[*SourceMap]) *ObjectTypeDef {
	if sourceMap.Self() == nil {
		return obj
	}
	obj = obj.Clone()
	obj.SourceMap = dagql.NonNull(sourceMap)
	return obj
}

// WithName renames the object to an already-final GraphQL name. This is an
// internal rename (the `__withName` field), only ever given a name that has
// already been normalized — the module-namespaced name from NamespaceObject,
// or an SDK-internal marker. Raw SDK names are normalized once at creation
// (NewObjectTypeDef). The name is stored verbatim: the legacy strcase rules
// are not idempotent (re-running them turns "ModuleAOverlay" into
// "ModuleAoverlay"), and a final name may come from a module whose rules
// differ from the caller's.
func (obj *ObjectTypeDef) WithName(name string) *ObjectTypeDef {
	obj = obj.Clone()
	obj.Name = name
	return obj
}

func (obj *ObjectTypeDef) WithSourceModuleName(sourceModuleName string) *ObjectTypeDef {
	obj = obj.Clone()
	obj.SourceModuleName = sourceModuleName
	return obj
}

func (obj *ObjectTypeDef) FieldByName(name string) (*FieldTypeDef, bool) {
	for _, field := range obj.Fields {
		if field.Self().Name == name {
			return field.Self(), true
		}
	}
	return nil, false
}

func (obj *ObjectTypeDef) FieldByOriginalName(name string) (*FieldTypeDef, bool) {
	for _, field := range obj.Fields {
		if field.Self().OriginalName == name {
			return field.Self(), true
		}
	}
	return nil, false
}

// FunctionByName finds a function by its schema name. A name in another
// casing matches if it normalizes to the function's name under the latest or
// the legacy rules (the object doesn't know which its module uses).
func (obj *ObjectTypeDef) FunctionByName(name string) (*Function, bool) {
	for _, fn := range obj.Functions {
		if fn.Self().Name == name {
			return fn.Self(), true
		}
	}
	for _, fn := range obj.Functions {
		if anyNamerMatches(fn.Self().Name, name, Namer.FieldName) {
			return fn.Self(), true
		}
	}
	return nil, false
}

func (obj *ObjectTypeDef) IsSubtypeOf(iface *InterfaceTypeDef, view call.View) bool {
	if obj == nil || iface == nil {
		return false
	}

	objFnByName := make(map[string]*Function)
	for _, fn := range obj.Functions {
		objFnByName[fn.Self().Name] = fn.Self()
	}
	objFieldByName := make(map[string]*FieldTypeDef)
	for _, field := range obj.Fields {
		objFieldByName[field.Self().Name] = field.Self()
	}

	for _, ifaceFnRes := range iface.Functions {
		ifaceFn := ifaceFnRes.Self()
		objFn, objFnExists := objFnByName[ifaceFn.Name]
		objField, objFieldExists := objFieldByName[ifaceFn.Name]

		if !objFnExists && !objFieldExists {
			return false
		}

		if objFieldExists {
			// check return type of field
			return objField.TypeDef.Self().IsSubtypeOf(ifaceFn.ReturnTypeForView(view).Self(), view)
		}

		// otherwise there can only be a match on the objFn
		if ok := objFn.IsSubtypeOf(ifaceFn, view); !ok {
			return false
		}
	}

	return true
}

func (obj *ObjectTypeDef) WithField(field dagql.ObjectResult[*FieldTypeDef]) *ObjectTypeDef {
	obj = obj.Clone()
	for i, existing := range obj.Fields {
		existingSelf := existing.Self()
		fieldSelf := field.Self()
		if existingSelf == nil || fieldSelf == nil {
			continue
		}
		switch {
		case existingSelf.OriginalName != "" && fieldSelf.OriginalName != "" && existingSelf.OriginalName == fieldSelf.OriginalName:
			obj.Fields[i] = field
			return obj
		case existingSelf.Name == fieldSelf.Name:
			obj.Fields[i] = field
			return obj
		}
	}
	obj.Fields = append(obj.Fields, field)
	return obj
}

func (obj *ObjectTypeDef) WithFunction(fn dagql.ObjectResult[*Function]) *ObjectTypeDef {
	obj = obj.Clone()
	for i, existing := range obj.Functions {
		existingSelf := existing.Self()
		fnSelf := fn.Self()
		if existingSelf == nil || fnSelf == nil {
			continue
		}
		switch {
		case existingSelf.OriginalName != "" && fnSelf.OriginalName != "" && existingSelf.OriginalName == fnSelf.OriginalName:
			obj.Functions[i] = fn
			return obj
		case existingSelf.Name == fnSelf.Name:
			obj.Functions[i] = fn
			return obj
		}
	}
	obj.Functions = append(obj.Functions, fn)
	return obj
}

func (obj *ObjectTypeDef) WithConstructor(fn dagql.ObjectResult[*Function]) *ObjectTypeDef {
	obj = obj.Clone()
	obj.Constructor = dagql.NonNull(fn)
	return obj
}

type FieldTypeDef struct {
	Name        string `field:"true" doc:"The name of the field in lowerCamelCase format." doNotCache:"simple field selection"`
	Description string `field:"true" doc:"A doc string for the field, if any." doNotCache:"simple field selection"`
	TypeDef     dagql.ObjectResult[*TypeDef]

	SourceMap dagql.Nullable[dagql.ObjectResult[*SourceMap]] `field:"true" doc:"The location of this field declaration."`

	Deprecated *string `field:"true" doc:"The reason this enum member is deprecated, if any."`

	// Below are not in public API

	// The original name of the object as provided by the SDK that defined it, used
	// when invoking the SDK so it doesn't need to think as hard about case conversions
	OriginalName string
}

// NewFieldTypeDef creates a field typedef, normalizing its name with the
// latest naming rules. Module typedefs use (Namer).NewFieldTypeDef.
func NewFieldTypeDef(name string, typeDef dagql.ObjectResult[*TypeDef], description string, deprecated *string) *FieldTypeDef {
	return LatestNamer.NewFieldTypeDef(name, typeDef, description, deprecated)
}

// NewFieldTypeDef creates a field typedef, normalizing its name with n.
func (n Namer) NewFieldTypeDef(name string, typeDef dagql.ObjectResult[*TypeDef], description string, deprecated *string) *FieldTypeDef {
	return &FieldTypeDef{
		Name:         n.FieldName(name),
		Description:  description,
		TypeDef:      typeDef,
		Deprecated:   deprecated,
		OriginalName: name,
	}
}

func (*FieldTypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "FieldTypeDef",
		NonNull:   true,
	}
}

func (*FieldTypeDef) TypeDescription() string {
	return dagql.FormatDescription(
		`A definition of a field on a custom object defined in a Module.`,
		`A field on an object has a static value, as opposed to a function on an
		object whose value is computed by invoking code (and can accept
		arguments).`)
}

var _ dagql.HasDependencyResults = (*FieldTypeDef)(nil)

func (field *FieldTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if field == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted field type def: nil field type def")
	}
	payload, err := encodePersistedFieldTypeDef(enc, field)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*FieldTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedFieldTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted field type def payload: %w", err)
	}
	return decodePersistedFieldTypeDef(ctx, dec, &persisted)
}

//nolint:dupl // symmetric with FunctionArg.AttachDependencyResults; each typedef kind walks its own fields
func (field *FieldTypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if field == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, 2)

	if field.TypeDef.Self() != nil {
		attached, err := attach(field.TypeDef)
		if err != nil {
			return nil, fmt.Errorf("attach field typedef type: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*TypeDef])
		if !ok {
			return nil, fmt.Errorf("attach field typedef type: unexpected result %T", attached)
		}
		field.TypeDef = typed
		owned = append(owned, typed)
	}
	if field.SourceMap.Valid && field.SourceMap.Value.Self() != nil {
		attached, err := attach(field.SourceMap.Value)
		if err != nil {
			return nil, fmt.Errorf("attach field typedef source map: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*SourceMap])
		if !ok {
			return nil, fmt.Errorf("attach field typedef source map: unexpected result %T", attached)
		}
		field.SourceMap = dagql.NonNull(typed)
		owned = append(owned, typed)
	}

	return owned, nil
}

func (field FieldTypeDef) Clone() *FieldTypeDef {
	cp := field
	return &cp
}

func (field *FieldTypeDef) WithTypeDef(typeDef dagql.ObjectResult[*TypeDef]) *FieldTypeDef {
	field = field.Clone()
	field.TypeDef = typeDef
	return field
}

func (field *FieldTypeDef) WithSourceMap(sourceMap dagql.ObjectResult[*SourceMap]) *FieldTypeDef {
	if sourceMap.Self() == nil {
		return field
	}
	field = field.Clone()
	field.SourceMap = dagql.NonNull(sourceMap)
	return field
}

type InterfaceTypeDef struct {
	// Name is the standardized name of the interface (CamelCase), as used for the interface in the graphql schema
	Name        string                                         `field:"true" doc:"The name of the interface." doNotCache:"simple field selection"`
	Description string                                         `field:"true" doc:"The doc string for the interface, if any." doNotCache:"simple field selection"`
	SourceMap   dagql.Nullable[dagql.ObjectResult[*SourceMap]] `field:"true" doc:"The location of this interface declaration."`
	Functions   dagql.ObjectResultArray[*Function]
	// SourceModuleName is currently only set when returning the TypeDef from the Objects field on Module
	SourceModuleName string `field:"true" doc:"If this InterfaceTypeDef is associated with a Module, the name of the module. Unset otherwise." doNotCache:"simple field selection"`

	// Below are not in public API

	// The original name of the interface as provided by the SDK that defined it, used
	// when invoking the SDK so it doesn't need to think as hard about case conversions
	OriginalName string
}

// NewInterfaceTypeDef creates an interface typedef, normalizing its name with
// the latest naming rules. Module typedefs use (Namer).NewInterfaceTypeDef.
func NewInterfaceTypeDef(name, description string) *InterfaceTypeDef {
	return LatestNamer.NewInterfaceTypeDef(name, description)
}

// NewInterfaceTypeDef creates an interface typedef, normalizing its name with
// n.
func (n Namer) NewInterfaceTypeDef(name, description string) *InterfaceTypeDef {
	return &InterfaceTypeDef{
		Name:         n.ObjectName(name),
		OriginalName: name,
		Description:  description,
	}
}

func (*InterfaceTypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "InterfaceTypeDef",
		NonNull:   true,
	}
}

func (*InterfaceTypeDef) TypeDescription() string {
	return "A definition of a custom interface defined in a Module."
}

var _ dagql.HasDependencyResults = (*InterfaceTypeDef)(nil)

func (iface *InterfaceTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if iface == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted interface type def: nil interface type def")
	}
	payload, err := encodePersistedInterfaceTypeDef(enc, iface)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*InterfaceTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedInterfaceTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted interface type def payload: %w", err)
	}
	return decodePersistedInterfaceTypeDef(ctx, dec, &persisted)
}

//nolint:dupl // symmetric with EnumTypeDef.AttachDependencyResults; each typedef kind walks its own fields
func (iface *InterfaceTypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if iface == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, 1+len(iface.Functions))

	if iface.SourceMap.Valid && iface.SourceMap.Value.Self() != nil {
		attached, err := attach(iface.SourceMap.Value)
		if err != nil {
			return nil, fmt.Errorf("attach interface typedef source map: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*SourceMap])
		if !ok {
			return nil, fmt.Errorf("attach interface typedef source map: unexpected result %T", attached)
		}
		iface.SourceMap = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	for i, fn := range iface.Functions {
		if fn.Self() == nil {
			continue
		}
		attached, err := attach(fn)
		if err != nil {
			return nil, fmt.Errorf("attach interface typedef function %d: %w", i, err)
		}
		typed, ok := attached.(dagql.ObjectResult[*Function])
		if !ok {
			return nil, fmt.Errorf("attach interface typedef function %d: unexpected result %T", i, attached)
		}
		iface.Functions[i] = typed
		owned = append(owned, typed)
	}

	return owned, nil
}

func (iface InterfaceTypeDef) Clone() *InterfaceTypeDef {
	cp := iface
	cp.Functions = append(dagql.ObjectResultArray[*Function](nil), iface.Functions...)
	return &cp
}

func (iface *InterfaceTypeDef) WithSourceMap(sourceMap dagql.ObjectResult[*SourceMap]) *InterfaceTypeDef {
	if sourceMap.Self() == nil {
		return iface
	}
	iface = iface.Clone()
	iface.SourceMap = dagql.NonNull(sourceMap)
	return iface
}

// WithName renames the interface to an already-final GraphQL name. See
// (*ObjectTypeDef).WithName for why the name is stored verbatim rather than
// re-normalized.
func (iface *InterfaceTypeDef) WithName(name string) *InterfaceTypeDef {
	iface = iface.Clone()
	iface.Name = name
	return iface
}

func (iface *InterfaceTypeDef) WithSourceModuleName(sourceModuleName string) *InterfaceTypeDef {
	iface = iface.Clone()
	iface.SourceModuleName = sourceModuleName
	return iface
}

func (iface *InterfaceTypeDef) IsSubtypeOf(otherIface *InterfaceTypeDef, view call.View) bool {
	if iface == nil || otherIface == nil {
		return false
	}

	ifaceFnByName := make(map[string]*Function)
	for _, fn := range iface.Functions {
		ifaceFnByName[fn.Self().Name] = fn.Self()
	}

	for _, otherIfaceFnRes := range otherIface.Functions {
		otherIfaceFn := otherIfaceFnRes.Self()
		ifaceFn, ok := ifaceFnByName[otherIfaceFn.Name]
		if !ok {
			return false
		}

		if ok := ifaceFn.IsSubtypeOf(otherIfaceFn, view); !ok {
			return false
		}
	}

	return true
}

func (iface *InterfaceTypeDef) WithFunction(fn dagql.ObjectResult[*Function]) *InterfaceTypeDef {
	iface = iface.Clone()
	for i, existing := range iface.Functions {
		existingSelf := existing.Self()
		fnSelf := fn.Self()
		if existingSelf == nil || fnSelf == nil {
			continue
		}
		switch {
		case existingSelf.OriginalName != "" && fnSelf.OriginalName != "" && existingSelf.OriginalName == fnSelf.OriginalName:
			iface.Functions[i] = fn
			return iface
		case existingSelf.Name == fnSelf.Name:
			iface.Functions[i] = fn
			return iface
		}
	}
	iface.Functions = append(iface.Functions, fn)
	return iface
}

type ScalarTypeDef struct {
	Name        string `field:"true" doc:"The name of the scalar." doNotCache:"simple field selection"`
	Description string `field:"true" doc:"A doc string for the scalar, if any." doNotCache:"simple field selection"`

	OriginalName string

	// SourceModuleName is currently only set when returning the TypeDef from the Scalars field on Module
	SourceModuleName string `field:"true" doc:"If this ScalarTypeDef is associated with a Module, the name of the module. Unset otherwise." doNotCache:"simple field selection"`
}

// NewScalarTypeDef creates a scalar typedef, normalizing its name with the
// latest naming rules. Module typedefs use (Namer).NewScalarTypeDef.
func NewScalarTypeDef(name, description string) *ScalarTypeDef {
	return LatestNamer.NewScalarTypeDef(name, description)
}

// NewScalarTypeDef creates a scalar typedef, normalizing its name with n.
func (n Namer) NewScalarTypeDef(name, description string) *ScalarTypeDef {
	return &ScalarTypeDef{
		Name:         n.ObjectName(name),
		OriginalName: name,
		Description:  description,
	}
}

func (*ScalarTypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "ScalarTypeDef",
		NonNull:   true,
	}
}

func (typeDef *ScalarTypeDef) TypeDescription() string {
	return "A definition of a custom scalar defined in a Module."
}

func (typeDef *ScalarTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	_ = enc
	if typeDef == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted scalar type def: nil scalar type def")
	}
	return encodePersistedObjectPayload(encodePersistedScalarTypeDef(typeDef))
}

func (*ScalarTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	_ = ctx
	_ = dec
	var persisted persistedScalarTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted scalar type def payload: %w", err)
	}
	return decodePersistedScalarTypeDef(&persisted), nil
}

func (typeDef ScalarTypeDef) Clone() *ScalarTypeDef {
	return &typeDef
}

// WithName renames the scalar to an already-final GraphQL name. See
// (*ObjectTypeDef).WithName for why the name is stored verbatim rather than
// re-normalized.
func (typeDef *ScalarTypeDef) WithName(name string) *ScalarTypeDef {
	typeDef = typeDef.Clone()
	typeDef.Name = name
	return typeDef
}

type ListTypeDef struct {
	ElementTypeDef dagql.ObjectResult[*TypeDef]
}

func (*ListTypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "ListTypeDef",
		NonNull:   true,
	}
}

func (*ListTypeDef) TypeDescription() string {
	return "A definition of a list type in a Module."
}

var _ dagql.HasDependencyResults = (*ListTypeDef)(nil)

func (typeDef *ListTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if typeDef == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted list type def: nil list type def")
	}
	payload, err := encodePersistedListTypeDef(enc, typeDef)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*ListTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedListTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted list type def payload: %w", err)
	}
	return decodePersistedListTypeDef(ctx, dec, &persisted)
}

func (typeDef *ListTypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if typeDef == nil || typeDef.ElementTypeDef.Self() == nil {
		return nil, nil
	}

	attached, err := attach(typeDef.ElementTypeDef)
	if err != nil {
		return nil, fmt.Errorf("attach list typedef element type: %w", err)
	}
	typed, ok := attached.(dagql.ObjectResult[*TypeDef])
	if !ok {
		return nil, fmt.Errorf("attach list typedef element type: unexpected result %T", attached)
	}
	typeDef.ElementTypeDef = typed
	return []dagql.AnyResult{typed}, nil
}

func (typeDef ListTypeDef) Clone() *ListTypeDef {
	return &typeDef
}

func (typeDef *ListTypeDef) WithElementTypeDef(elementTypeDef dagql.ObjectResult[*TypeDef]) *ListTypeDef {
	typeDef = typeDef.Clone()
	typeDef.ElementTypeDef = elementTypeDef
	return typeDef
}

type InputTypeDef struct {
	Name   string `field:"true" doc:"The name of the input object." doNotCache:"simple field selection"`
	Fields dagql.ObjectResultArray[*FieldTypeDef]
}

func (*InputTypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "InputTypeDef",
		NonNull:   true,
	}
}

func (*InputTypeDef) TypeDescription() string {
	return `A graphql input type, which is essentially just a group of named args.
This is currently only used to represent pre-existing usage of graphql input types
in the core API. It is not used by user modules and shouldn't ever be as user
module accept input objects via their id rather than graphql input types.`
}

var _ dagql.HasDependencyResults = (*InputTypeDef)(nil)

func (typeDef *InputTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if typeDef == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted input type def: nil input type def")
	}
	payload, err := encodePersistedInputTypeDef(enc, typeDef)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*InputTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedInputTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted input type def payload: %w", err)
	}
	return decodePersistedInputTypeDef(ctx, dec, &persisted)
}

func (typeDef *InputTypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if typeDef == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, len(typeDef.Fields))
	for i, field := range typeDef.Fields {
		if field.Self() == nil {
			continue
		}
		attached, err := attach(field)
		if err != nil {
			return nil, fmt.Errorf("attach input typedef field %d: %w", i, err)
		}
		typed, ok := attached.(dagql.ObjectResult[*FieldTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach input typedef field %d: unexpected result %T", i, attached)
		}
		typeDef.Fields[i] = typed
		owned = append(owned, typed)
	}
	return owned, nil
}

func (typeDef InputTypeDef) Clone() *InputTypeDef {
	cp := typeDef
	cp.Fields = append(dagql.ObjectResultArray[*FieldTypeDef](nil), typeDef.Fields...)
	return &cp
}

func (typeDef *InputTypeDef) ToInputObjectSpec() dagql.InputObjectSpec {
	spec := dagql.InputObjectSpec{
		Name: typeDef.Name,
	}
	for _, field := range typeDef.Fields {
		fieldSelf := field.Self()
		spec.Fields.Add(dagql.InputSpec{
			Name:        fieldSelf.Name,
			Description: fieldSelf.Description,
			Type:        fieldSelf.TypeDef.Self().ToInput(),
		})
	}
	return spec
}

func (typeDef *InputTypeDef) WithField(field dagql.ObjectResult[*FieldTypeDef]) *InputTypeDef {
	typeDef = typeDef.Clone()
	typeDef.Fields = append(typeDef.Fields, field)
	return typeDef
}

type EnumTypeDef struct {
	// Name is the standardized name of the enum (CamelCase), as used for the enum in the graphql schema
	Name        string `field:"true" doc:"The name of the enum." doNotCache:"simple field selection"`
	Description string `field:"true" doc:"A doc string for the enum, if any." doNotCache:"simple field selection"`
	Members     dagql.ObjectResultArray[*EnumMemberTypeDef]
	SourceMap   dagql.Nullable[dagql.ObjectResult[*SourceMap]] `field:"true" doc:"The location of this enum declaration."`

	// SourceModuleName is currently only set when returning the TypeDef from the Enum field on Module
	SourceModuleName string `field:"true" doc:"If this EnumTypeDef is associated with a Module, the name of the module. Unset otherwise." doNotCache:"simple field selection"`

	// Below are not in public API

	// The original name of the enum as provided by the SDK that defined it, used
	// when invoking the SDK so it doesn't need to think as hard about case conversions
	OriginalName string
}

func (*EnumTypeDef) Type() *ast.Type {
	return &ast.Type{
		NamedType: "EnumTypeDef",
		NonNull:   true,
	}
}

func (*EnumTypeDef) TypeDescription() string {
	return "A definition of a custom enum defined in a Module."
}

var _ dagql.HasDependencyResults = (*EnumTypeDef)(nil)

func (enum *EnumTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if enum == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted enum type def: nil enum type def")
	}
	payload, err := encodePersistedEnumTypeDef(enc, enum)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*EnumTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedEnumTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted enum type def payload: %w", err)
	}
	return decodePersistedEnumTypeDef(ctx, dec, &persisted)
}

//nolint:dupl // symmetric with InterfaceTypeDef.AttachDependencyResults; each typedef kind walks its own fields
func (enum *EnumTypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if enum == nil {
		return nil, nil
	}

	owned := make([]dagql.AnyResult, 0, 1+len(enum.Members))

	if enum.SourceMap.Valid && enum.SourceMap.Value.Self() != nil {
		attached, err := attach(enum.SourceMap.Value)
		if err != nil {
			return nil, fmt.Errorf("attach enum typedef source map: %w", err)
		}
		typed, ok := attached.(dagql.ObjectResult[*SourceMap])
		if !ok {
			return nil, fmt.Errorf("attach enum typedef source map: unexpected result %T", attached)
		}
		enum.SourceMap = dagql.NonNull(typed)
		owned = append(owned, typed)
	}
	for i, member := range enum.Members {
		if member.Self() == nil {
			continue
		}
		attached, err := attach(member)
		if err != nil {
			return nil, fmt.Errorf("attach enum typedef member %d: %w", i, err)
		}
		typed, ok := attached.(dagql.ObjectResult[*EnumMemberTypeDef])
		if !ok {
			return nil, fmt.Errorf("attach enum typedef member %d: unexpected result %T", i, attached)
		}
		enum.Members[i] = typed
		owned = append(owned, typed)
	}

	return owned, nil
}

// NewEnumTypeDef creates an enum typedef, normalizing its name with the
// latest naming rules. Module typedefs use (Namer).NewEnumTypeDef.
func NewEnumTypeDef(name, description string, sourceMap dagql.ObjectResult[*SourceMap]) *EnumTypeDef {
	return LatestNamer.NewEnumTypeDef(name, description, sourceMap)
}

// NewEnumTypeDef creates an enum typedef, normalizing its name with n.
func (n Namer) NewEnumTypeDef(name, description string, sourceMap dagql.ObjectResult[*SourceMap]) *EnumTypeDef {
	typedef := &EnumTypeDef{
		Name:         n.ObjectName(name),
		OriginalName: name,
		Description:  description,
	}
	if sourceMap.Self() != nil {
		typedef.SourceMap = dagql.NonNull(sourceMap)
	}
	return typedef
}

func (enum EnumTypeDef) Clone() *EnumTypeDef {
	cp := enum
	cp.Members = append(dagql.ObjectResultArray[*EnumMemberTypeDef](nil), enum.Members...)
	return &cp
}

// WithName renames the enum to an already-final GraphQL name. See
// (*ObjectTypeDef).WithName for why the name is stored verbatim rather than
// re-normalized.
func (enum *EnumTypeDef) WithName(name string) *EnumTypeDef {
	enum = enum.Clone()
	enum.Name = name
	return enum
}

func (enum *EnumTypeDef) WithSourceMap(sourceMap dagql.ObjectResult[*SourceMap]) *EnumTypeDef {
	if sourceMap.Self() == nil {
		return enum
	}
	enum = enum.Clone()
	enum.SourceMap = dagql.NonNull(sourceMap)
	return enum
}

func (enum *EnumTypeDef) WithSourceModuleName(sourceModuleName string) *EnumTypeDef {
	enum = enum.Clone()
	enum.SourceModuleName = sourceModuleName
	return enum
}

func (enum *EnumTypeDef) WithMember(member dagql.ObjectResult[*EnumMemberTypeDef]) (*EnumTypeDef, error) {
	enum = enum.Clone()
	memberSelf := member.Self()
	if memberSelf == nil {
		return enum, nil
	}

	replacementIdx := -1
	for i, existing := range enum.Members {
		existingSelf := existing.Self()
		if existingSelf == nil {
			continue
		}
		switch {
		case existingSelf.OriginalName != "" && memberSelf.OriginalName != "" && existingSelf.OriginalName == memberSelf.OriginalName:
			replacementIdx = i
		case existingSelf.Name == memberSelf.Name:
			replacementIdx = i
		}
		if replacementIdx != -1 {
			break
		}
	}

	pattern := `^[a-zA-Z_][a-zA-Z0-9_]*$`
	if !regexp.MustCompile(pattern).MatchString(memberSelf.Name) {
		return nil, fmt.Errorf("enum name %q is not valid (only letters, digits and underscores are allowed)", memberSelf.Name)
	}
	for i, existing := range enum.Members {
		if i == replacementIdx {
			continue
		}
		existingSelf := existing.Self()
		if existingSelf == nil {
			continue
		}
		if existingSelf.Name == memberSelf.Name {
			return nil, fmt.Errorf("enum %q is already defined", memberSelf.Name)
		}
		if memberSelf.Value != "" && existingSelf.Value == memberSelf.Value {
			return nil, fmt.Errorf("enum %q is already defined with value %q", existingSelf.Name, memberSelf.Value)
		}
	}
	if replacementIdx != -1 {
		enum.Members[replacementIdx] = member
		return enum, nil
	}
	enum.Members = append(enum.Members, member)
	return enum, nil
}

type EnumMemberTypeDef struct {
	Name        string                                         `field:"true" doc:"The name of the enum member." doNotCache:"simple field selection"`
	Value       string                                         `field:"true" doc:"The value of the enum member" doNotCache:"simple field selection"`
	Description string                                         `field:"true" doc:"A doc string for the enum member, if any." doNotCache:"simple field selection"`
	SourceMap   dagql.Nullable[dagql.ObjectResult[*SourceMap]] `field:"true" doc:"The location of this enum member declaration."`
	Deprecated  *string                                        `field:"true" doc:"The reason this enum member is deprecated, if any."`

	OriginalName string
}

func (*EnumMemberTypeDef) Type() *ast.Type {
	return &ast.Type{
		// FIXME: currently preserved as a legacy type (since we don't support
		// renaming types)
		NamedType: "EnumValueTypeDef",
		NonNull:   true,
	}
}

func (*EnumMemberTypeDef) TypeDescription() string {
	return "A definition of a value in a custom enum defined in a Module."
}

var _ dagql.HasDependencyResults = (*EnumMemberTypeDef)(nil)

func (enumValue *EnumMemberTypeDef) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	if enumValue == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted enum member type def: nil enum member type def")
	}
	payload, err := encodePersistedEnumMemberTypeDef(enc, enumValue)
	if err != nil {
		return dagql.PersistedObjectEncoding{}, err
	}
	return encodePersistedObjectPayload(payload)
}

func (*EnumMemberTypeDef) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	var persisted persistedEnumMemberTypeDef
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted enum member type def payload: %w", err)
	}
	return decodePersistedEnumMemberTypeDef(ctx, dec, &persisted)
}

func (enumValue *EnumMemberTypeDef) AttachDependencyResults(
	ctx context.Context,
	_ dagql.AnyResult,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	if enumValue == nil || !enumValue.SourceMap.Valid || enumValue.SourceMap.Value.Self() == nil {
		return nil, nil
	}

	attached, err := attach(enumValue.SourceMap.Value)
	if err != nil {
		return nil, fmt.Errorf("attach enum member source map: %w", err)
	}
	typed, ok := attached.(dagql.ObjectResult[*SourceMap])
	if !ok {
		return nil, fmt.Errorf("attach enum member source map: unexpected result %T", attached)
	}
	enumValue.SourceMap = dagql.NonNull(typed)
	return []dagql.AnyResult{typed}, nil
}

// NewEnumMemberTypeDef creates an enum member, normalizing its name with the
// latest naming rules. Module typedefs use (Namer).NewEnumMemberTypeDef.
func NewEnumMemberTypeDef(name, value, description string, deprecated *string, sourceMap dagql.ObjectResult[*SourceMap]) *EnumMemberTypeDef {
	return LatestNamer.NewEnumMemberTypeDef(name, value, description, deprecated, sourceMap)
}

// NewEnumMemberTypeDef creates an enum member, normalizing its name with n.
func (n Namer) NewEnumMemberTypeDef(name, value, description string, deprecated *string, sourceMap dagql.ObjectResult[*SourceMap]) *EnumMemberTypeDef {
	typedef := &EnumMemberTypeDef{
		OriginalName: name,
		Name:         n.EnumMemberName(name),
		Value:        value,
		Description:  description,
		Deprecated:   deprecated,
	}
	if sourceMap.Self() != nil {
		typedef.SourceMap = dagql.NonNull(sourceMap)
	}
	return typedef
}

func NewEnumValueTypeDef(name, value, description string, deprecated *string, sourceMap dagql.ObjectResult[*SourceMap]) *EnumMemberTypeDef {
	typedef := &EnumMemberTypeDef{
		OriginalName: name,
		Name:         value,
		Value:        value,
		Description:  description,
		Deprecated:   deprecated,
	}
	if sourceMap.Self() != nil {
		typedef.SourceMap = dagql.NonNull(sourceMap)
	}
	return typedef
}

func (enumValue EnumMemberTypeDef) Clone() *EnumMemberTypeDef {
	return &enumValue
}

// WithName renames the enum member to an already-final GraphQL name. See
// (*ObjectTypeDef).WithName for why the name is stored verbatim rather than
// re-normalized.
func (enumValue *EnumMemberTypeDef) WithName(name string) *EnumMemberTypeDef {
	enumValue = enumValue.Clone()
	enumValue.Name = name
	return enumValue
}

func (enumValue *EnumMemberTypeDef) WithSourceMap(sourceMap dagql.ObjectResult[*SourceMap]) *EnumMemberTypeDef {
	if sourceMap.Self() == nil {
		return enumValue
	}
	enumValue = enumValue.Clone()
	enumValue.SourceMap = dagql.NonNull(sourceMap)
	return enumValue
}

func (enumValue *EnumMemberTypeDef) EnumValueDirectives() []*ast.Directive {
	directives := []*ast.Directive{}

	if enumValue.Deprecated != nil {
		dir := &ast.Directive{Name: "deprecated"}
		if reason := *enumValue.Deprecated; reason != "" {
			dir.Arguments = ast.ArgumentList{
				&ast.Argument{
					Name: "reason",
					Value: &ast.Value{
						Kind: ast.StringValue,
						Raw:  reason,
					},
				},
			}
		}
		directives = append(directives, dir)
	}

	if enumValue.Value != "" && enumValue.Value != enumValue.Name {
		directives = append(directives, &ast.Directive{
			Name: "enumValue",
			Arguments: ast.ArgumentList{
				&ast.Argument{
					Name: "value",
					Value: &ast.Value{
						Kind: ast.StringValue,
						Raw:  enumValue.Value,
					},
				},
			},
		})
	}

	return directives
}

type TypeDefKind string

func (k TypeDefKind) String() string {
	return string(k)
}

var TypeDefKinds = dagql.NewEnum[TypeDefKind]()

var (
	TypeDefKindString = TypeDefKinds.Register("STRING_KIND", "A string value.")
	_                 = TypeDefKinds.AliasView("STRING", "STRING_KIND", enumView)

	TypeDefKindInteger = TypeDefKinds.Register("INTEGER_KIND", "An integer value.")
	_                  = TypeDefKinds.AliasView("INTEGER", "INTEGER_KIND", enumView)

	TypeDefKindFloat = TypeDefKinds.Register("FLOAT_KIND", "A float value.")
	_                = TypeDefKinds.AliasView("FLOAT", "FLOAT_KIND", enumView)

	TypeDefKindBoolean = TypeDefKinds.Register("BOOLEAN_KIND", "A boolean value.")
	_                  = TypeDefKinds.AliasView("BOOLEAN", "BOOLEAN_KIND", enumView)

	TypeDefKindScalar = TypeDefKinds.Register("SCALAR_KIND", "A scalar value of any basic kind.")
	_                 = TypeDefKinds.AliasView("SCALAR", "SCALAR_KIND", enumView)

	TypeDefKindList = TypeDefKinds.Register("LIST_KIND",
		"Always paired with a ListTypeDef.",
		"A list of values all having the same type.")
	_ = TypeDefKinds.AliasView("LIST", "LIST_KIND", enumView)

	TypeDefKindObject = TypeDefKinds.Register("OBJECT_KIND",
		"Always paired with an ObjectTypeDef.",
		"A named type defined in the GraphQL schema, with fields and functions.")
	_ = TypeDefKinds.AliasView("OBJECT", "OBJECT_KIND", enumView)

	TypeDefKindInterface = TypeDefKinds.Register("INTERFACE_KIND",
		"Always paired with an InterfaceTypeDef.",
		`A named type of functions that can be matched+implemented by other objects+interfaces.`)
	_ = TypeDefKinds.AliasView("INTERFACE", "INTERFACE_KIND", enumView)

	TypeDefKindInput = TypeDefKinds.Register("INPUT_KIND",
		`A graphql input type, used only when representing the core API via TypeDefs.`)
	_ = TypeDefKinds.AliasView("INPUT", "INPUT_KIND", enumView)

	TypeDefKindVoid = TypeDefKinds.Register("VOID_KIND",
		"A special kind used to signify that no value is returned.",
		`This is used for functions that have no return value. The outer TypeDef
		specifying this Kind is always Optional, as the Void is never actually
		represented.`,
	)
	_ = TypeDefKinds.AliasView("VOID", "VOID_KIND", enumView)

	TypeDefKindEnum = TypeDefKinds.Register("ENUM_KIND",
		"A GraphQL enum type and its values",
		"Always paired with an EnumTypeDef.",
	)
	_ = TypeDefKinds.AliasView("ENUM", "ENUM_KIND", enumView)
)

func (k TypeDefKind) Type() *ast.Type {
	return &ast.Type{
		NamedType: "TypeDefKind",
		NonNull:   true,
	}
}

func (k TypeDefKind) TypeDescription() string {
	return `Distinguishes the different kinds of TypeDefs.`
}

func (k TypeDefKind) Decoder() dagql.InputDecoder {
	return TypeDefKinds
}

func (k TypeDefKind) ToLiteral() call.Literal {
	return TypeDefKinds.Literal(k)
}

type FunctionCall struct {
	ResultScope dagql.ResultScope       `json:"-"`
	Name        string                  `field:"true" doc:"The name of the function being called."`
	ParentName  string                  `field:"true" doc:"The name of the parent object of the function being called. If the function is top-level to the module, this is the name of the module."`
	Parent      JSON                    `field:"true" doc:"The value of the parent object of the function being called. If the function is top-level to the module, this is always an empty object."`
	InputArgs   []*FunctionCallArgValue `field:"true" doc:"The argument values the function is being invoked with."`

	returnState *functionCallReturnState

	// borrowed holds what the call's work borrowed the session's resources
	// through (BorrowSessionResourcesOf), engine-side only like parentTyped.
	borrowed *functionCallBorrowed

	// ownerSecretRead records that the call, or a call it made, read a
	// secret from the host of its trusted owner on an agent's behalf (see
	// MarkOwnerSecretRead). Engine-side only, like callerAgent; shared by
	// copies, like returnState.
	ownerSecretRead *atomic.Bool

	// overMixedRun records that a call the function's code made computed over
	// a mixed run (NoteCallOverMixedRun). Engine-side only; shared by copies.
	overMixedRun *atomic.Bool

	// prompted records that the call, or a call it made, asked the user a
	// question (see MarkPrompted). Engine-side only; shared by copies.
	prompted *promptedMark

	// madeFor is the function call that the engine made this one for, to run it
	// on this one's result, if any: a call of a module entrypoint, for the
	// evaluation of the entrypoint's runtime. Its client isn't an ancestor of
	// this call's, so marking this call marks it (MarkPrompted,
	// MarkOwnerSecretRead). Engine-side only.
	madeFor *FunctionCall

	// parentTyped is the receiver object the function was called on, carrying its
	// dagql ID. It is engine-side only (not persisted, not sent to the module),
	// and backs Query.currentNode so a module can reference the object that
	// received the call. Nil for top-level / constructor calls.
	parentTyped dagql.AnyResult

	// callerAgent is the agent whose turn dispatched this function call,
	// carried engine-side only (not persisted, not sent to the module), like
	// parentTyped. It backs core.CallerAgent for the nested API calls the
	// function makes: message provenance and the waits-for deadlock guard
	// both need to know which agent is acting, and a Go context value cannot
	// cross the module-execution boundary. Stamped by modfunc from its own
	// CallerAgent resolution, so it propagates through arbitrarily nested
	// module calls. Zero when the call did not originate from an agent turn.
	callerAgent dagql.ObjectResult[*Agent]

	// composingAgentHandle propagates initial-composition lineage across module
	// client boundaries without changing callerAgent's provenance semantics.
	// Like callerAgent, it is set at dispatch and never part of a cache key.
	composingAgentHandle string

	// inheritedAgentHandle propagates a nested exec client's inherited agent
	// (see core.inheritedAgentHandle) to the module functions it calls:
	// lineage only, like composingAgentHandle, set at dispatch and never part
	// of a cache key.
	inheritedAgentHandle string

	// processSpan is the span that the processes started for this call parent
	// their telemetry to, carried engine-side only like callerAgent. A module
	// entrypoint sets it to the function call span: its module process is
	// otherwise parented to the entrypoint's own withExec, which buries the
	// function body inside the entrypoint's plumbing.
	processSpan trace.SpanContext

	// callerRecipe is the recipe digest of this function call, carried
	// engine-side only like processSpan: the calls the module makes to answer
	// it are made under it (dagql.CallerRecipe), across the module client's
	// boundary, which a Go context value doesn't cross.
	callerRecipe digest.Digest

	// readScope is what the part reads made under this function call count
	// as (dagql.CurrentReadScope), carried engine-side only like
	// callerRecipe, for the same reason: the module's requests to answer it
	// count as reads made under it.
	readScope dagql.ReadScope

	// waitNode is the run whose work is this function call
	// (dagql.CurrentWaitNode), carried engine-side only like callerRecipe, for
	// the same reason: the cache's wait graph puts the waits of the module's
	// requests under it, to find a cycle between sessions.
	waitNode dagql.WaitNode

	// readCollector collects what this function call reads of the commit it
	// runs at, when the cache records it (dagql.CurrentReadCollector), carried
	// engine-side only like readScope: the calls the module's requests make
	// are the function's direct calls.
	readCollector *dagql.ReadCollector
	// observed collects what the call's work is handed, when its inputs hold
	// observed directories (dagql.ObservedCollector), carried engine-side
	// only like readScope, for the same reason.
	observed *dagql.ObservedCollector

	// engineWork marks a call made as the engine's own work (WithEngineWork),
	// such as an SDK building a module's runtime. It is carried engine-side
	// only like processSpan: the calls its module makes are the engine's own
	// work too, and their telemetry is internal.
	engineWork bool

	// plumbingSpan holds the work that runs this call without being its body,
	// carried engine-side only like processSpan. A module entrypoint sets it
	// to its own span, so that its module process's dependency loading lands
	// there too (see WithModuleProcessRequest).
	plumbingSpan trace.SpanContext

	// cacheTTLSeconds is the explicit TTL of the call's function, carried
	// engine-side only like processSpan. A module entrypoint runs such a call
	// in a new exec each time dagql evaluates it.
	cacheTTLSeconds int64

	// moduleProcess marks a call whose runtime runs the function in a process
	// that the call starts, as a module entrypoint does. That process serves
	// the module, like the process of a container runtime.
	moduleProcess bool

	// processCallDigest is the callDigest a module entrypoint was given for
	// this call, carried engine-side only like processSpan. The entrypoint
	// sets it on its module process's exec as ModuleCallDigestEnv, which is
	// how the engine tells that exec apart (see IsModuleProcessExec).
	processCallDigest string
}

// CacheTTLSeconds returns the explicit TTL of the call's function, and 0 when
// it has none.
func (fnCall *FunctionCall) CacheTTLSeconds() int64 {
	if fnCall == nil {
		return 0
	}
	return fnCall.cacheTTLSeconds
}

// PlumbingSpanContext returns the span holding the work that runs this call
// without being its body, if the call's runtime set one.
func (fnCall *FunctionCall) PlumbingSpanContext() trace.SpanContext {
	if fnCall == nil {
		return trace.SpanContext{}
	}
	return fnCall.plumbingSpan
}

// SetPlumbingSpanContext sets the span holding the work that runs this call
// without being its body.
func (fnCall *FunctionCall) SetPlumbingSpanContext(spanCtx trace.SpanContext) {
	fnCall.plumbingSpan = spanCtx
}

// ProcessSpanContext returns the span that the processes started for this call
// parent their telemetry to, if the call's runtime set one.
func (fnCall *FunctionCall) ProcessSpanContext() trace.SpanContext {
	if fnCall == nil {
		return trace.SpanContext{}
	}
	return fnCall.processSpan
}

// SetProcessSpanContext sets the span that the processes started for this call
// parent their telemetry to.
func (fnCall *FunctionCall) SetProcessSpanContext(spanCtx trace.SpanContext) {
	fnCall.processSpan = spanCtx
}

// SetModuleProcess marks the call of a module entrypoint. The marker is apart
// from the process span, so serving the module does not depend on telemetry.
func (fnCall *FunctionCall) SetModuleProcess() {
	fnCall.moduleProcess = true
}

// ModuleCallDigestEnv is part of the module entrypoint contract. An
// entrypoint whose call declares the nullable callDigest argument must set
// this environment variable to the callDigest it received on the exec that
// runs the function, its module process, and on no other exec. The variable
// keys that exec on the call, and the engine treats that exec as the module
// process: only it serves the module, reports its telemetry and logs to the
// function call, and gets the function error file
// (engineutil.FunctionErrorPathEnv). The entrypoint's other execs, such as
// the ones building the module, keep their own span and logs. Without a
// callDigest, every exec the call starts is taken for the module process, as
// before the contract named the variable (see IsModuleProcessExec).
//
// It lives here rather than with the rest of the entrypoint plumbing
// (core/sdk/entrypoint, core/sdk/dang/v2) because the exec code that reads it
// is in this package, which those import.
const ModuleCallDigestEnv = "DAGGER_MODULE_CALL_DIGEST"

// SetProcessCallDigest records the callDigest a module entrypoint is given
// for the call, which marks the exec of its module process (see
// IsModuleProcessExec). An entrypoint that declares no callDigest is given
// none.
func (fnCall *FunctionCall) SetProcessCallDigest(digest string) {
	fnCall.processCallDigest = digest
}

// MarksModuleProcess reports whether the call's module process is the one
// exec that ModuleCallDigestEnv marks, rather than every exec the call
// starts.
func (fnCall *FunctionCall) MarksModuleProcess() bool {
	return fnCall != nil && fnCall.moduleProcess && fnCall.processCallDigest != ""
}

// IsModuleProcessExec reports whether an exec with the environment env,
// started for fnCall, runs fnCall's module process: the process that serves
// the module and runs the function. Only that exec gets the module, reports
// to the function call's span, and can report the function's error (see
// engineutil.FunctionErrorPathEnv); the others, such as the ones building the
// module, keep their own span and logs.
//
// The module process is the exec whose ModuleCallDigestEnv is the callDigest
// the engine gave the call. A call given no callDigest, by an entrypoint that
// declares none, can't tell the module process apart, so every exec it
// starts is taken for it, as before the marker existed.
func IsModuleProcessExec(fnCall *FunctionCall, env []string) bool {
	if fnCall == nil || !fnCall.moduleProcess {
		return false
	}
	if fnCall.processCallDigest == "" {
		return true
	}
	// The last setting of a variable wins, as the process sees it.
	for i := len(env) - 1; i >= 0; i-- {
		name, value, _ := strings.Cut(env[i], "=")
		if name == ModuleCallDigestEnv {
			return value == fnCall.processCallDigest
		}
	}
	return false
}

// CurrentModuleProcessCall returns the call that the current client runs, if
// that call runs its function in a process it starts, and nil otherwise. A
// process that the call starts serves the call's module; a process that this
// process starts gets no call, so it does not.
func CurrentModuleProcessCall(ctx context.Context) (*FunctionCall, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	fnCall, err := query.CurrentFunctionCall(ctx)
	switch {
	case errors.Is(err, ErrNoCurrentFunctionCall), errors.Is(err, ErrNoCurrentModule):
		return nil, nil
	case err != nil:
		return nil, err
	case fnCall == nil || !fnCall.moduleProcess:
		return nil, nil
	}
	return fnCall, nil
}

// ModuleProcessModule returns the module of the call that the current client
// runs, if that call runs its function in a process it starts (see
// CurrentModuleProcessCall).
func ModuleProcessModule(ctx context.Context) (dagql.ObjectResult[*Module], error) {
	var none dagql.ObjectResult[*Module]
	fnCall, err := CurrentModuleProcessCall(ctx)
	if err != nil || fnCall == nil {
		return none, err
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return none, err
	}
	return query.CurrentModule(ctx)
}

// CallerAgent returns the agent whose turn dispatched this function call, if
// the call originated from one.
func (fnCall *FunctionCall) CallerAgent() (dagql.ObjectResult[*Agent], bool) {
	if fnCall == nil || fnCall.callerAgent.Self() == nil {
		return dagql.ObjectResult[*Agent]{}, false
	}
	return fnCall.callerAgent, true
}

// SetCallerAgent stamps the agent whose turn dispatched this function call.
func (fnCall *FunctionCall) SetCallerAgent(agent dagql.ObjectResult[*Agent]) {
	fnCall.callerAgent = agent
}

// CallerRecipe returns the recipe digest of this function call, which the
// calls its module makes name as their caller (dagql.CallerRecipe).
func (fnCall *FunctionCall) CallerRecipe() digest.Digest {
	if fnCall == nil {
		return ""
	}
	return fnCall.callerRecipe
}

// ReadScope returns what the part reads made under this function call count
// as, which the requests its module makes carry (dagql.ContextWithReadScope).
func (fnCall *FunctionCall) ReadScope() dagql.ReadScope {
	if fnCall == nil {
		return dagql.ReadScope{}
	}
	return fnCall.readScope
}

// WaitNode returns the run whose work this function call is, which the requests
// its module makes carry (dagql.ContextWithWaitNode).
func (fnCall *FunctionCall) WaitNode() dagql.WaitNode {
	if fnCall == nil {
		return dagql.WaitNode{}
	}
	return fnCall.waitNode
}

// ContextForRequests returns ctx carrying what the requests this function
// call's module makes are made under: the function call as their caller, what
// their part reads count as, the collector of what they read when the cache
// records it, what it is handed (dagql.WithObservedCollector), and the run
// whose work the function call is. A function call that has none of them, such
// as the nil one of an ordinary exec's client, leaves ctx as it is, so what the
// exec's own requests carry stays.
func (fnCall *FunctionCall) ContextForRequests(ctx context.Context) context.Context {
	if caller := fnCall.CallerRecipe(); caller != "" {
		ctx = dagql.ContextWithCallerRecipe(ctx, caller)
	}
	ctx = dagql.ContextWithReadScope(ctx, fnCall.ReadScope())
	// The calls the module makes are the function's direct calls, which the
	// cache records what it reads from.
	if rc := fnCall.ReadCollector(); rc != nil {
		ctx = dagql.ContextWithReadCollector(ctx, rc)
	}
	ctx = dagql.WithObservedCollector(ctx, fnCall.ObservedCollector())
	return dagql.ContextWithWaitNode(ctx, fnCall.WaitNode())
}

// MarkOwnerSecretRead records that the call read a secret through its
// owner's host with the owner's approval, for one agent (see
// Server.AuthorizeSecret). The call's result is derived from that secret,
// while nothing in its cache key says so: ModuleFunction.Call then keeps it
// from being reused, so another session, agent or caller cannot get it
// without asking. The call it was made for is marked too, as it uses the
// result.
func (fnCall *FunctionCall) MarkOwnerSecretRead() {
	if fnCall == nil {
		return
	}
	fnCall.madeFor.MarkOwnerSecretRead()
	if fnCall.ownerSecretRead != nil {
		fnCall.ownerSecretRead.Store(true)
	}
}

// OwnerSecretRead reports whether MarkOwnerSecretRead was called.
func (fnCall *FunctionCall) OwnerSecretRead() bool {
	return fnCall != nil && fnCall.ownerSecretRead != nil && fnCall.ownerSecretRead.Load()
}

// promptedMark is whether a function call asked the user a question, and what
// to do when it first does. Copies of the call share it.
type promptedMark struct {
	marked atomic.Bool
	// onFirst is the call's decision to decline reuse of its result
	// (FunctionCall.declineReuseWhenPrompted), made by the call's own
	// resolver. It can be set after the call is marked, so whoever sets it
	// checks marked, and it is safe to run twice.
	onFirst atomic.Pointer[func()]
}

// MarkPrompted records that the call asked the user a question (see
// Query.prompt). Its result may depend on the answer, which nothing in its
// cache key says, so it is never reused: unlike a call that read its owner's
// secret, not even when it returns a result the cache already holds, since
// that result can encode the answer too (a build made only on a yes, say)
// without carrying anything another session lacks.
//
// The call declines reuse (dagql.DeclineReuse) as it is first marked, before
// the answer comes: the callers that joined the call while the user is asked
// are released at once, to ask the user themselves, rather than being given the
// answer of one. The call it was made for is marked too, as it uses the result.
func (fnCall *FunctionCall) MarkPrompted() {
	if fnCall == nil {
		return
	}
	fnCall.madeFor.MarkPrompted()
	if fnCall.prompted == nil {
		return
	}
	if !fnCall.prompted.marked.CompareAndSwap(false, true) {
		return
	}
	if decline := fnCall.prompted.onFirst.Load(); decline != nil {
		(*decline)()
	}
}

// declineReuseWhenPrompted has the call decline reuse of its result when it
// asks the user a question: ctx is the context of the call's own resolver
// (dagql.DeclineReuse reads it).
func (fnCall *FunctionCall) declineReuseWhenPrompted(ctx context.Context) {
	if fnCall == nil || fnCall.prompted == nil {
		return
	}
	decline := func() { dagql.DeclineReuse(ctx) }
	fnCall.prompted.onFirst.Store(&decline)
	if fnCall.prompted.marked.Load() {
		decline()
	}
}

// Prompted reports whether MarkPrompted was called.
func (fnCall *FunctionCall) Prompted() bool {
	return fnCall != nil && fnCall.prompted != nil && fnCall.prompted.marked.Load()
}

// ReadCollector returns the collector of what this function call reads, which
// the requests its module makes carry (dagql.ContextWithReadCollector), or nil
// for a call that is not being recorded.
func (fnCall *FunctionCall) ReadCollector() *dagql.ReadCollector {
	if fnCall == nil {
		return nil
	}
	return fnCall.readCollector
}

// ObservedCollector returns what collects the gets of this function call's
// work, or nil, for the requests its module makes to carry
// (dagql.WithObservedCollector).
func (fnCall *FunctionCall) ObservedCollector() *dagql.ObservedCollector {
	if fnCall == nil {
		return nil
	}
	return fnCall.observed
}

// EngineWork reports whether the call was made as the engine's own work
// (see FunctionCall.engineWork).
func (fnCall *FunctionCall) EngineWork() bool {
	return fnCall != nil && fnCall.engineWork
}

// ParentTyped returns the receiver object the function was called on (with its
// dagql ID), or nil for a top-level / constructor call. It backs
// Query.currentNode.
func (fnCall *FunctionCall) ParentTyped() dagql.AnyResult {
	if fnCall == nil {
		return nil
	}
	return fnCall.parentTyped
}

type persistedFunctionCall FunctionCall

type functionCallReturnState struct {
	mu     sync.Mutex
	set    bool
	result functionCallReturn
}

type functionCallReturn struct {
	Value   any
	ErrorID dagql.ID[*Error]
	// Error is an error returned by value rather than by ID, as a module
	// entrypoint's process reports one (FunctionErrorReport).
	Error    *Error
	HasError bool
}

// APIView returns what the API shows of the call: the fields of its type, and
// the means to return its result (returnValue, returnError), which reach the
// call itself through its return state. It holds nothing of the run that
// serves the call, such as its wait node, what its work borrowed, or the
// closures that decline reuse of its result.
//
// The API's result of Query.currentFunctionCall is the view. The cache keeps
// that result for as long as the session lives, while the engine drops its own
// reference to the call when the client's work ends (releaseHeavyState in
// engine/server). A result that held the call itself would keep the run
// alive after that, for the rest of the session.
func (fnCall *FunctionCall) APIView() *FunctionCall {
	if fnCall == nil {
		return nil
	}
	return &FunctionCall{
		Name:        fnCall.Name,
		ParentName:  fnCall.ParentName,
		Parent:      fnCall.Parent,
		InputArgs:   fnCall.InputArgs,
		returnState: fnCall.returnState,
	}
}

func newFunctionCall(fnCall FunctionCall) *FunctionCall {
	fnCall.returnState = &functionCallReturnState{}
	fnCall.ownerSecretRead = &atomic.Bool{}
	fnCall.overMixedRun = &atomic.Bool{}
	fnCall.prompted = &promptedMark{}
	return &fnCall
}

// runUnder makes the call the work of the cached call whose resolver runs under
// ctx. The requests the call's module makes come through a client of its own,
// which Go context values don't reach, so the call carries to them what ctx
// says of the run (see ContextForRequests).
func (fnCall *FunctionCall) runUnder(ctx context.Context) {
	fnCall.declineReuseWhenPrompted(ctx)
	// Stamp the agent whose turn dispatched this call, so the function's own
	// nested API calls can resolve it (core.CallerAgent): message provenance
	// and the waits-for deadlock guard read it at the engine's central
	// enqueue/await paths. CallerAgent rather than AgentFromContext, so a
	// module function calling another module function propagates the agent
	// through arbitrary nesting.
	if caller, ok := CallerAgent(ctx); ok {
		fnCall.SetCallerAgent(caller)
	}
	fnCall.composingAgentHandle = composingAgentHandle(ctx)
	fnCall.inheritedAgentHandle = inheritedAgentHandle(ctx)
	// The cached call, which the cache installed as the caller of what runs
	// under it, is the caller of the calls the module makes.
	fnCall.callerRecipe = dagql.CallerRecipe(ctx)
	// The part reads they make count as reads made under the cached call,
	// which the recipe alone doesn't say: a session-bound call's own reads
	// count, under the call above it.
	fnCall.readScope = dagql.CurrentReadScope(ctx)
	// The waits of those calls are the waits of this one's run, in the cache's
	// wait graph: that is how a cycle between sessions through the module's
	// requests is found.
	fnCall.waitNode = dagql.CurrentWaitNode(ctx)
	// The calls the module makes are the direct calls of the cached call that
	// the cache records what it reads from.
	fnCall.readCollector = dagql.CurrentReadCollector(ctx)
	// A call made as the engine's own work, such as an SDK building a
	// module's runtime, carries that to everything its module does to answer
	// it: its calls are internal in telemetry, as the engine's own selects
	// are, down through any module it calls in turn.
	fnCall.engineWork = IsEngineWork(ctx)
}

// functionCallBorrowed holds what a call's work used that may hold
// resources the session lent it, for a call whose result must require them.
type functionCallBorrowed struct {
	mu      sync.Mutex
	results []dagql.AnyResult
	// notify is told of each result as it is recorded, outside mu: the cache
	// learns what the call's result requires while the call runs, not only when
	// it ends.
	notify func(dagql.AnyResult)
}

// trackBorrowing has the call record what its work borrows, so its result
// can require it. A call of a module that declares git clients does: its
// code may be lent the session's git credentials, which its key doesn't
// name. Each result is also told to notify as it is recorded, so that the
// callers of other sessions that joined the call and lack what the result
// requires are released at once (dagql.RequireSessionResourcesOf).
func (fnCall *FunctionCall) trackBorrowing(notify func(dagql.AnyResult)) {
	fnCall.borrowed = &functionCallBorrowed{notify: notify}
}

// trackBorrowingUnder has the call track what its work borrows, and has the
// result of the cached call whose resolver runs under ctx require it.
func (fnCall *FunctionCall) trackBorrowingUnder(ctx context.Context) {
	fnCall.trackBorrowing(func(res dagql.AnyResult) {
		// Only an early notice: a result the cache doesn't hold is reported when
		// the call ends, by requireBorrowed.
		_ = dagql.RequireSessionResourcesOf(ctx, res)
	})
}

// requireBorrowed has the result of the cached call whose resolver runs under
// ctx require what the call's work borrowed of the session's resources, which
// the cached call's key doesn't name.
func (fnCall *FunctionCall) requireBorrowed(ctx context.Context) error {
	return dagql.RequireSessionResourcesOf(ctx, fnCall.borrowedResults()...)
}

// noteOverMixedRun tells the cached call whose resolver runs under ctx that it
// computed over a mixed run, if a call that the call's code made did
// (NoteCallOverMixedRun).
func (fnCall *FunctionCall) noteOverMixedRun(ctx context.Context) {
	if fnCall.overMixedRun.Load() {
		dagql.NoteOverMixedRun(ctx)
	}
}

// TracksBorrowing reports whether the call records what its work borrows
// (see trackBorrowing).
func (fnCall *FunctionCall) TracksBorrowing() bool {
	return fnCall != nil && fnCall.borrowed != nil
}

// BorrowSessionResourcesOf records that the call's work fetched res with
// resources the session lent it, if the call tracks borrowing. The call's
// result then requires the session resources res requires
// (dagql.RequireSessionResourcesOf). A call that doesn't track it, such as
// that of an entrypoint member other than runtime, has no result that the
// cache gives to other sessions.
func (fnCall *FunctionCall) BorrowSessionResourcesOf(res dagql.AnyResult) {
	if !fnCall.TracksBorrowing() {
		return
	}
	fnCall.borrowed.add(res)
}

// NoteWorkResult records a module function's result that the call's work
// obtained, executed or from cache, if the call tracks borrowing: that
// result may have been computed with credentials lent to its own call, and
// what the work derives from it, a string for one, carries no dependency on
// it.
func (fnCall *FunctionCall) NoteWorkResult(res dagql.AnyResult) {
	if !fnCall.TracksBorrowing() {
		return
	}
	fnCall.borrowed.add(res)
}

func (b *functionCallBorrowed) add(res dagql.AnyResult) {
	b.mu.Lock()
	b.results = append(b.results, res)
	b.mu.Unlock()
	if b.notify != nil {
		b.notify(res)
	}
}

func (fnCall *FunctionCall) borrowedResults() []dagql.AnyResult {
	if fnCall == nil || fnCall.borrowed == nil {
		return nil
	}
	fnCall.borrowed.mu.Lock()
	defer fnCall.borrowed.mu.Unlock()
	return slices.Clone(fnCall.borrowed.results)
}

var _ dagql.PersistedObject = (*FunctionCall)(nil)
var _ dagql.PersistedObjectDecoder = (*FunctionCall)(nil)

func (*FunctionCall) Type() *ast.Type {
	return &ast.Type{
		NamedType: "FunctionCall",
		NonNull:   true,
	}
}

func (*FunctionCall) TypeDescription() string {
	return "An active function call."
}

func (fnCall *FunctionCall) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	_ = enc
	if fnCall == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted function call: nil function call")
	}
	return encodePersistedObjectPayload(persistedFunctionCall(*fnCall))
}

func (*FunctionCall) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	_ = ctx
	_ = dec
	var persisted persistedFunctionCall
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted function call payload: %w", err)
	}
	fnCall := FunctionCall(persisted)
	return &fnCall, nil
}

func (fnCall *FunctionCall) ReturnValue(ctx context.Context, val JSON) error {
	_ = ctx

	var returnValue any
	if val != nil {
		dec := json.NewDecoder(bytes.NewReader(val.Bytes()))
		dec.UseNumber()
		if err := dec.Decode(&returnValue); err != nil {
			return fmt.Errorf("decode function return value: %w", err)
		}
	}
	return fnCall.setReturn(functionCallReturn{Value: returnValue})
}

func (fnCall *FunctionCall) ReturnError(ctx context.Context, errID dagql.ID[*Error]) error {
	_ = ctx

	return fnCall.setReturn(functionCallReturn{
		ErrorID:  errID,
		HasError: true,
	})
}

func (fnCall *FunctionCall) setReturn(result functionCallReturn) error {
	if fnCall == nil || fnCall.returnState == nil {
		return fmt.Errorf("function call is not active")
	}

	fnCall.returnState.mu.Lock()
	defer fnCall.returnState.mu.Unlock()

	if fnCall.returnState.set {
		return fmt.Errorf("function call return already set")
	}

	fnCall.returnState.result = result
	fnCall.returnState.set = true
	return nil
}

func (fnCall *FunctionCall) returnResult() (functionCallReturn, bool, error) {
	if fnCall == nil || fnCall.returnState == nil {
		return functionCallReturn{}, false, fmt.Errorf("function call is not active")
	}

	fnCall.returnState.mu.Lock()
	defer fnCall.returnState.mu.Unlock()

	return fnCall.returnState.result, fnCall.returnState.set, nil
}

type FunctionCallArgValue struct {
	Name  string `field:"true" doc:"The name of the argument."`
	Value JSON   `field:"true" doc:"The value of the argument represented as a JSON serialized string."`
}

type persistedFunctionCallArgValue FunctionCallArgValue

var _ dagql.PersistedObject = (*FunctionCallArgValue)(nil)
var _ dagql.PersistedObjectDecoder = (*FunctionCallArgValue)(nil)

func (*FunctionCallArgValue) Type() *ast.Type {
	return &ast.Type{
		NamedType: "FunctionCallArgValue",
		NonNull:   true,
	}
}

func (*FunctionCallArgValue) TypeDescription() string {
	return "A value passed as a named argument to a function call."
}

func (arg *FunctionCallArgValue) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	_ = enc
	if arg == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted function call arg value: nil function call arg value")
	}
	return encodePersistedObjectPayload(persistedFunctionCallArgValue(*arg))
}

func (*FunctionCallArgValue) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	_ = ctx
	_ = dec
	var persisted persistedFunctionCallArgValue
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted function call arg value payload: %w", err)
	}
	arg := FunctionCallArgValue(persisted)
	return &arg, nil
}

type SourceMap struct {
	Module   string `field:"true" doc:"The module dependency this was declared in."`
	Filename string `field:"true" doc:"The filename from the module source."`
	Line     int    `field:"true" doc:"The line number within the filename."`
	Column   int    `field:"true" doc:"The column number within the line."`
	// The URL to the file is not a field: it names a commit, which the source
	// map must not, so SourceMap.url is resolved from the module that owns the
	// source map when it is selected (see moduleSchema.sourceMapURL).
}

var _ dagql.PersistedObject = (*SourceMap)(nil)
var _ dagql.PersistedObjectDecoder = (*SourceMap)(nil)

func (*SourceMap) Type() *ast.Type {
	return &ast.Type{
		NamedType: "SourceMap",
		NonNull:   true,
	}
}

func (*SourceMap) TypeDescription() string {
	return "Source location information."
}

func (sourceMap *SourceMap) EncodePersistedObject(ctx context.Context, enc *dagql.PersistEncodeContext) (dagql.PersistedObjectEncoding, error) {
	_ = ctx
	_ = enc
	if sourceMap == nil {
		return dagql.PersistedObjectEncoding{}, fmt.Errorf("encode persisted source map: nil source map")
	}
	return encodePersistedObjectPayload(encodePersistedSourceMap(sourceMap))
}

func (*SourceMap) DecodePersistedObject(ctx context.Context, dec *dagql.PersistDecodeContext, payload json.RawMessage) (dagql.Typed, error) {
	_ = ctx
	_ = dec
	var persisted persistedSourceMap
	if err := json.Unmarshal(payload, &persisted); err != nil {
		return nil, fmt.Errorf("decode persisted source map payload: %w", err)
	}
	return decodePersistedSourceMap(&persisted), nil
}

func (sourceMap SourceMap) Clone() *SourceMap {
	cp := sourceMap
	return &cp
}

func (sourceMap *SourceMap) TypeDirective() *ast.Directive {
	if sourceMap == nil {
		return nil
	}

	directive := &ast.Directive{
		Name:      "sourceMap",
		Arguments: ast.ArgumentList{},
	}
	if sourceMap.Module != "" {
		directive.Arguments = append(directive.Arguments, &ast.Argument{
			Name: "module",
			Value: &ast.Value{
				Kind: ast.StringValue,
				Raw:  sourceMap.Module,
			},
		})
	}
	if sourceMap.Filename != "" {
		directive.Arguments = append(directive.Arguments, &ast.Argument{
			Name: "filename",
			Value: &ast.Value{
				Kind: ast.StringValue,
				Raw:  sourceMap.Filename,
			},
		})
	}
	if sourceMap.Line != 0 {
		directive.Arguments = append(directive.Arguments, &ast.Argument{
			Name: "line",
			Value: &ast.Value{
				Kind: ast.IntValue,
				Raw:  fmt.Sprint(sourceMap.Line),
			},
		})
	}
	if sourceMap.Column != 0 {
		directive.Arguments = append(directive.Arguments, &ast.Argument{
			Name: "column",
			Value: &ast.Value{
				Kind: ast.IntValue,
				Raw:  fmt.Sprint(sourceMap.Column),
			},
		})
	}
	return directive
}

type persistedSourceMap struct {
	Module   string `json:"module,omitempty"`
	Filename string `json:"filename,omitempty"`
	Line     int    `json:"line,omitempty"`
	Column   int    `json:"column,omitempty"`
}

type persistedFunctionArg struct {
	Name              string   `json:"name,omitempty"`
	Description       string   `json:"description,omitempty"`
	SourceMapResultID uint64   `json:"sourceMapResultID,omitempty"`
	TypeDefResultID   uint64   `json:"typeDefResultID,omitempty"`
	DefaultValue      JSON     `json:"defaultValue,omitempty"`
	DefaultPath       string   `json:"defaultPath,omitempty"`
	DefaultAddress    string   `json:"defaultAddress,omitempty"`
	Ignore            []string `json:"ignore,omitempty"`
	Deprecated        *string  `json:"deprecated,omitempty"`
	OriginalName      string   `json:"originalName,omitempty"`
	Batch             bool     `json:"batch,omitempty"`
}

type persistedFunction struct {
	AuthoredReturnTypeResultID uint64              `json:"checkReturnTypeResultID,omitempty"`
	Name                       string              `json:"name,omitempty"`
	Description                string              `json:"description,omitempty"`
	ArgResultIDs               []uint64            `json:"argResultIDs,omitempty"`
	ReturnTypeResultID         uint64              `json:"returnTypeResultID,omitempty"`
	Deprecated                 *string             `json:"deprecated,omitempty"`
	SourceMapResultID          uint64              `json:"sourceMapResultID,omitempty"`
	SourceModuleName           string              `json:"sourceModuleName,omitempty"`
	CachePolicy                FunctionCachePolicy `json:"cachePolicy,omitempty"`
	CacheTTLSeconds            *int64              `json:"cacheTTLSeconds,omitempty"`
	IsCheck                    bool                `json:"isCheck,omitempty"`
	IsGenerator                bool                `json:"isGenerator,omitempty"`
	IsUp                       bool                `json:"isUp,omitempty"`
	IsAgent                    bool                `json:"isAgent,omitempty"`
	ParentOriginalName         string              `json:"parentOriginalName,omitempty"`
	OriginalName               string              `json:"originalName,omitempty"`
}

type persistedTypeDef struct {
	Kind                TypeDefKind `json:"kind,omitempty"`
	Optional            bool        `json:"optional,omitempty"`
	AsListResultID      uint64      `json:"asListResultID,omitempty"`
	AsObjectResultID    uint64      `json:"asObjectResultID,omitempty"`
	AsInterfaceResultID uint64      `json:"asInterfaceResultID,omitempty"`
	AsInputResultID     uint64      `json:"asInputResultID,omitempty"`
	AsScalarResultID    uint64      `json:"asScalarResultID,omitempty"`
	AsEnumResultID      uint64      `json:"asEnumResultID,omitempty"`
}

type persistedObjectTypeDef struct {
	Collection *CollectionConfig `json:"collection,omitempty"`

	Name                string   `json:"name,omitempty"`
	Description         string   `json:"description,omitempty"`
	SourceMapResultID   uint64   `json:"sourceMapResultID,omitempty"`
	FieldResultIDs      []uint64 `json:"fieldResultIDs,omitempty"`
	FunctionResultIDs   []uint64 `json:"functionResultIDs,omitempty"`
	ConstructorResultID uint64   `json:"constructorResultID,omitempty"`
	Deprecated          *string  `json:"deprecated,omitempty"`
	SourceModuleName    string   `json:"sourceModuleName,omitempty"`
	OriginalName        string   `json:"originalName,omitempty"`
}

type persistedFieldTypeDef struct {
	Name              string  `json:"name,omitempty"`
	Description       string  `json:"description,omitempty"`
	TypeDefResultID   uint64  `json:"typeDefResultID,omitempty"`
	SourceMapResultID uint64  `json:"sourceMapResultID,omitempty"`
	Deprecated        *string `json:"deprecated,omitempty"`
	OriginalName      string  `json:"originalName,omitempty"`
}

type persistedInterfaceTypeDef struct {
	Name              string   `json:"name,omitempty"`
	Description       string   `json:"description,omitempty"`
	SourceMapResultID uint64   `json:"sourceMapResultID,omitempty"`
	FunctionResultIDs []uint64 `json:"functionResultIDs,omitempty"`
	SourceModuleName  string   `json:"sourceModuleName,omitempty"`
	OriginalName      string   `json:"originalName,omitempty"`
}

type persistedScalarTypeDef struct {
	Name             string `json:"name,omitempty"`
	Description      string `json:"description,omitempty"`
	OriginalName     string `json:"originalName,omitempty"`
	SourceModuleName string `json:"sourceModuleName,omitempty"`
}

type persistedListTypeDef struct {
	ElementTypeDefResultID uint64 `json:"elementTypeDefResultID,omitempty"`
}

type persistedInputTypeDef struct {
	Name           string   `json:"name,omitempty"`
	FieldResultIDs []uint64 `json:"fieldResultIDs,omitempty"`
}

type persistedEnumTypeDef struct {
	Name              string   `json:"name,omitempty"`
	Description       string   `json:"description,omitempty"`
	MemberResultIDs   []uint64 `json:"memberResultIDs,omitempty"`
	SourceMapResultID uint64   `json:"sourceMapResultID,omitempty"`
	SourceModuleName  string   `json:"sourceModuleName,omitempty"`
	OriginalName      string   `json:"originalName,omitempty"`
}

type persistedEnumMemberTypeDef struct {
	Name              string  `json:"name,omitempty"`
	Value             string  `json:"value,omitempty"`
	Description       string  `json:"description,omitempty"`
	SourceMapResultID uint64  `json:"sourceMapResultID,omitempty"`
	Deprecated        *string `json:"deprecated,omitempty"`
	OriginalName      string  `json:"originalName,omitempty"`
}

func encodePersistedSourceMap(sourceMap *SourceMap) *persistedSourceMap {
	if sourceMap == nil {
		return nil
	}
	return &persistedSourceMap{
		Module:   sourceMap.Module,
		Filename: sourceMap.Filename,
		Line:     sourceMap.Line,
		Column:   sourceMap.Column,
	}
}

func decodePersistedSourceMap(sourceMap *persistedSourceMap) *SourceMap {
	if sourceMap == nil {
		return nil
	}
	return &SourceMap{
		Module:   sourceMap.Module,
		Filename: sourceMap.Filename,
		Line:     sourceMap.Line,
		Column:   sourceMap.Column,
	}
}

func encodePersistedFunctionArg(enc *dagql.PersistEncodeContext, arg *FunctionArg) (*persistedFunctionArg, error) {
	if arg == nil {
		return nil, nil
	}
	payload := &persistedFunctionArg{
		Name:           arg.Name,
		Description:    arg.Description,
		DefaultValue:   arg.DefaultValue,
		DefaultPath:    arg.DefaultPath,
		DefaultAddress: arg.DefaultAddress,
		Ignore:         append([]string(nil), arg.Ignore...),
		Deprecated:     arg.Deprecated,
		OriginalName:   arg.OriginalName,
		Batch:          arg.Batch,
	}
	typeDefID, err := encodePersistedObjectRef(enc, arg.TypeDef, "function arg type def")
	if err != nil {
		return nil, err
	}
	payload.TypeDefResultID = typeDefID
	if arg.SourceMap.Valid && arg.SourceMap.Value.Self() != nil {
		sourceMapID, err := encodePersistedObjectRef(enc, arg.SourceMap.Value, "function arg source map")
		if err != nil {
			return nil, err
		}
		payload.SourceMapResultID = sourceMapID
	}
	return payload, nil
}

func decodePersistedFunctionArg(ctx context.Context, dec *dagql.PersistDecodeContext, arg *persistedFunctionArg) (*FunctionArg, error) {
	if arg == nil {
		return nil, nil
	}
	typeDef, err := loadPersistedObjectResultByResultID[*TypeDef](ctx, dec, arg.TypeDefResultID, "function arg type def")
	if err != nil {
		return nil, err
	}
	decoded := &FunctionArg{
		Name:           arg.Name,
		Description:    arg.Description,
		TypeDef:        typeDef,
		DefaultValue:   arg.DefaultValue,
		DefaultPath:    arg.DefaultPath,
		DefaultAddress: arg.DefaultAddress,
		Ignore:         append([]string(nil), arg.Ignore...),
		Deprecated:     arg.Deprecated,
		OriginalName:   arg.OriginalName,
		Batch:          arg.Batch,
	}
	if arg.SourceMapResultID != 0 {
		sourceMap, err := loadPersistedObjectResultByResultID[*SourceMap](ctx, dec, arg.SourceMapResultID, "function arg source map")
		if err != nil {
			return nil, err
		}
		decoded.SourceMap = dagql.NonNull(sourceMap)
	}
	return decoded, nil
}

func encodePersistedFunction(enc *dagql.PersistEncodeContext, fn *Function) (*persistedFunction, error) {
	if fn == nil {
		return nil, nil
	}
	payload := &persistedFunction{
		Name:               fn.Name,
		Description:        fn.Description,
		Deprecated:         fn.Deprecated,
		SourceModuleName:   fn.SourceModuleName,
		CachePolicy:        fn.CachePolicy,
		IsCheck:            fn.IsCheck,
		IsGenerator:        fn.IsGenerator,
		IsUp:               fn.IsUp,
		IsAgent:            fn.IsAgent,
		ParentOriginalName: fn.ParentOriginalName,
		OriginalName:       fn.OriginalName,
	}
	returnTypeID, err := encodePersistedObjectRef(enc, fn.ReturnType, "function return type")
	if err != nil {
		return nil, err
	}
	payload.ReturnTypeResultID = returnTypeID
	if fn.AuthoredReturnType.Self() != nil {
		payload.AuthoredReturnTypeResultID, err = encodePersistedObjectRef(enc, fn.AuthoredReturnType, "authored return type")
		if err != nil {
			return nil, err
		}
	}
	if fn.SourceMap.Valid && fn.SourceMap.Value.Self() != nil {
		sourceMapID, err := encodePersistedObjectRef(enc, fn.SourceMap.Value, "function source map")
		if err != nil {
			return nil, err
		}
		payload.SourceMapResultID = sourceMapID
	}
	if fn.CacheTTLSeconds.Valid {
		ttl := int64(fn.CacheTTLSeconds.Value)
		payload.CacheTTLSeconds = &ttl
	}
	payload.ArgResultIDs = make([]uint64, 0, len(fn.Args))
	for _, arg := range fn.Args {
		argID, err := encodePersistedObjectRef(enc, arg, "function arg")
		if err != nil {
			return nil, err
		}
		payload.ArgResultIDs = append(payload.ArgResultIDs, argID)
	}
	return payload, nil
}

func decodePersistedFunction(ctx context.Context, dec *dagql.PersistDecodeContext, fn *persistedFunction) (*Function, error) {
	if fn == nil {
		return nil, nil
	}
	returnType, err := loadPersistedObjectResultByResultID[*TypeDef](ctx, dec, fn.ReturnTypeResultID, "function return type")
	if err != nil {
		return nil, err
	}
	decoded := &Function{
		Name:               fn.Name,
		Description:        fn.Description,
		ReturnType:         returnType,
		Deprecated:         fn.Deprecated,
		SourceModuleName:   fn.SourceModuleName,
		CachePolicy:        fn.CachePolicy,
		IsCheck:            fn.IsCheck,
		IsGenerator:        fn.IsGenerator,
		IsUp:               fn.IsUp,
		IsAgent:            fn.IsAgent,
		ParentOriginalName: fn.ParentOriginalName,
		OriginalName:       fn.OriginalName,
	}
	if fn.AuthoredReturnTypeResultID != 0 {
		decoded.AuthoredReturnType, err = loadPersistedObjectResultByResultID[*TypeDef](ctx, dec, fn.AuthoredReturnTypeResultID, "authored return type")
		if err != nil {
			return nil, err
		}
	}
	if fn.SourceMapResultID != 0 {
		sourceMap, err := loadPersistedObjectResultByResultID[*SourceMap](ctx, dec, fn.SourceMapResultID, "function source map")
		if err != nil {
			return nil, err
		}
		decoded.SourceMap = dagql.NonNull(sourceMap)
	}
	if fn.CacheTTLSeconds != nil {
		decoded.CacheTTLSeconds = dagql.NonNull(dagql.Int(*fn.CacheTTLSeconds))
	}
	decoded.Args = make(dagql.ObjectResultArray[*FunctionArg], 0, len(fn.ArgResultIDs))
	for _, argID := range fn.ArgResultIDs {
		arg, err := loadPersistedObjectResultByResultID[*FunctionArg](ctx, dec, argID, "function arg")
		if err != nil {
			return nil, err
		}
		decoded.Args = append(decoded.Args, arg)
	}
	return decoded, nil
}

func encodePersistedTypeDef(enc *dagql.PersistEncodeContext, typeDef *TypeDef) (*persistedTypeDef, error) {
	if typeDef == nil {
		return nil, nil
	}
	payload := &persistedTypeDef{
		Kind:     typeDef.Kind,
		Optional: typeDef.Optional,
	}
	if typeDef.AsList.Valid {
		resultID, err := encodePersistedObjectRef(enc, typeDef.AsList.Value, "typedef list")
		if err != nil {
			return nil, err
		}
		payload.AsListResultID = resultID
	}
	if typeDef.AsObject.Valid {
		resultID, err := encodePersistedObjectRef(enc, typeDef.AsObject.Value, "typedef object")
		if err != nil {
			return nil, err
		}
		payload.AsObjectResultID = resultID
	}
	if typeDef.AsInterface.Valid {
		resultID, err := encodePersistedObjectRef(enc, typeDef.AsInterface.Value, "typedef interface")
		if err != nil {
			return nil, err
		}
		payload.AsInterfaceResultID = resultID
	}
	if typeDef.AsInput.Valid {
		resultID, err := encodePersistedObjectRef(enc, typeDef.AsInput.Value, "typedef input")
		if err != nil {
			return nil, err
		}
		payload.AsInputResultID = resultID
	}
	if typeDef.AsScalar.Valid {
		resultID, err := encodePersistedObjectRef(enc, typeDef.AsScalar.Value, "typedef scalar")
		if err != nil {
			return nil, err
		}
		payload.AsScalarResultID = resultID
	}
	if typeDef.AsEnum.Valid {
		resultID, err := encodePersistedObjectRef(enc, typeDef.AsEnum.Value, "typedef enum")
		if err != nil {
			return nil, err
		}
		payload.AsEnumResultID = resultID
	}
	return payload, nil
}

func decodePersistedTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, typeDef *persistedTypeDef) (*TypeDef, error) {
	if typeDef == nil {
		return nil, nil
	}
	decoded := &TypeDef{
		Kind:     typeDef.Kind,
		Optional: typeDef.Optional,
	}
	if typeDef.AsListResultID != 0 {
		list, err := loadPersistedObjectResultByResultID[*ListTypeDef](ctx, dec, typeDef.AsListResultID, "typedef list")
		if err != nil {
			return nil, err
		}
		decoded.AsList = dagql.NonNull(list)
	}
	if typeDef.AsObjectResultID != 0 {
		obj, err := loadPersistedObjectResultByResultID[*ObjectTypeDef](ctx, dec, typeDef.AsObjectResultID, "typedef object")
		if err != nil {
			return nil, err
		}
		decoded.AsObject = dagql.NonNull(obj)
	}
	if typeDef.AsInterfaceResultID != 0 {
		iface, err := loadPersistedObjectResultByResultID[*InterfaceTypeDef](ctx, dec, typeDef.AsInterfaceResultID, "typedef interface")
		if err != nil {
			return nil, err
		}
		decoded.AsInterface = dagql.NonNull(iface)
	}
	if typeDef.AsInputResultID != 0 {
		input, err := loadPersistedObjectResultByResultID[*InputTypeDef](ctx, dec, typeDef.AsInputResultID, "typedef input")
		if err != nil {
			return nil, err
		}
		decoded.AsInput = dagql.NonNull(input)
	}
	if typeDef.AsScalarResultID != 0 {
		scalar, err := loadPersistedObjectResultByResultID[*ScalarTypeDef](ctx, dec, typeDef.AsScalarResultID, "typedef scalar")
		if err != nil {
			return nil, err
		}
		decoded.AsScalar = dagql.NonNull(scalar)
	}
	if typeDef.AsEnumResultID != 0 {
		enum, err := loadPersistedObjectResultByResultID[*EnumTypeDef](ctx, dec, typeDef.AsEnumResultID, "typedef enum")
		if err != nil {
			return nil, err
		}
		decoded.AsEnum = dagql.NonNull(enum)
	}
	return decoded.syncName(), nil
}

func encodePersistedObjectTypeDef(enc *dagql.PersistEncodeContext, obj *ObjectTypeDef) (*persistedObjectTypeDef, error) {
	if obj == nil {
		return nil, nil
	}
	payload := &persistedObjectTypeDef{
		Collection:        obj.Collection,
		Name:              obj.Name,
		Description:       obj.Description,
		Deprecated:        obj.Deprecated,
		SourceModuleName:  obj.SourceModuleName,
		OriginalName:      obj.OriginalName,
		FieldResultIDs:    make([]uint64, 0, len(obj.Fields)),
		FunctionResultIDs: make([]uint64, 0, len(obj.Functions)),
	}
	if obj.SourceMap.Valid && obj.SourceMap.Value.Self() != nil {
		sourceMapID, err := encodePersistedObjectRef(enc, obj.SourceMap.Value, "object typedef source map")
		if err != nil {
			return nil, err
		}
		payload.SourceMapResultID = sourceMapID
	}
	for _, field := range obj.Fields {
		fieldID, err := encodePersistedObjectRef(enc, field, "object typedef field")
		if err != nil {
			return nil, err
		}
		payload.FieldResultIDs = append(payload.FieldResultIDs, fieldID)
	}
	for _, fn := range obj.Functions {
		fnID, err := encodePersistedObjectRef(enc, fn, "object typedef function")
		if err != nil {
			return nil, err
		}
		payload.FunctionResultIDs = append(payload.FunctionResultIDs, fnID)
	}
	if obj.Constructor.Valid {
		constructorID, err := encodePersistedObjectRef(enc, obj.Constructor.Value, "object typedef constructor")
		if err != nil {
			return nil, err
		}
		payload.ConstructorResultID = constructorID
	}
	return payload, nil
}

func decodePersistedObjectTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, obj *persistedObjectTypeDef) (*ObjectTypeDef, error) {
	if obj == nil {
		return nil, nil
	}
	decoded := &ObjectTypeDef{
		Collection:       obj.Collection,
		Name:             obj.Name,
		Description:      obj.Description,
		Deprecated:       obj.Deprecated,
		SourceModuleName: obj.SourceModuleName,
		OriginalName:     obj.OriginalName,
		Fields:           make(dagql.ObjectResultArray[*FieldTypeDef], 0, len(obj.FieldResultIDs)),
		Functions:        make(dagql.ObjectResultArray[*Function], 0, len(obj.FunctionResultIDs)),
	}
	if obj.SourceMapResultID != 0 {
		sourceMap, err := loadPersistedObjectResultByResultID[*SourceMap](ctx, dec, obj.SourceMapResultID, "object typedef source map")
		if err != nil {
			return nil, err
		}
		decoded.SourceMap = dagql.NonNull(sourceMap)
	}
	for _, fieldID := range obj.FieldResultIDs {
		field, err := loadPersistedObjectResultByResultID[*FieldTypeDef](ctx, dec, fieldID, "object typedef field")
		if err != nil {
			return nil, err
		}
		decoded.Fields = append(decoded.Fields, field)
	}
	for _, fnID := range obj.FunctionResultIDs {
		fn, err := loadPersistedObjectResultByResultID[*Function](ctx, dec, fnID, "object typedef function")
		if err != nil {
			return nil, err
		}
		decoded.Functions = append(decoded.Functions, fn)
	}
	if obj.ConstructorResultID != 0 {
		constructor, err := loadPersistedObjectResultByResultID[*Function](ctx, dec, obj.ConstructorResultID, "object typedef constructor")
		if err != nil {
			return nil, err
		}
		decoded.Constructor = dagql.NonNull(constructor)
	}
	return decoded, nil
}

func encodePersistedFieldTypeDef(enc *dagql.PersistEncodeContext, field *FieldTypeDef) (*persistedFieldTypeDef, error) {
	if field == nil {
		return nil, nil
	}
	payload := &persistedFieldTypeDef{
		Name:         field.Name,
		Description:  field.Description,
		Deprecated:   field.Deprecated,
		OriginalName: field.OriginalName,
	}
	typeDefID, err := encodePersistedObjectRef(enc, field.TypeDef, "field typedef type")
	if err != nil {
		return nil, err
	}
	payload.TypeDefResultID = typeDefID
	if field.SourceMap.Valid && field.SourceMap.Value.Self() != nil {
		sourceMapID, err := encodePersistedObjectRef(enc, field.SourceMap.Value, "field typedef source map")
		if err != nil {
			return nil, err
		}
		payload.SourceMapResultID = sourceMapID
	}
	return payload, nil
}

func decodePersistedFieldTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, field *persistedFieldTypeDef) (*FieldTypeDef, error) {
	if field == nil {
		return nil, nil
	}
	typeDef, err := loadPersistedObjectResultByResultID[*TypeDef](ctx, dec, field.TypeDefResultID, "field typedef type")
	if err != nil {
		return nil, err
	}
	decoded := &FieldTypeDef{
		Name:         field.Name,
		Description:  field.Description,
		TypeDef:      typeDef,
		Deprecated:   field.Deprecated,
		OriginalName: field.OriginalName,
	}
	if field.SourceMapResultID != 0 {
		sourceMap, err := loadPersistedObjectResultByResultID[*SourceMap](ctx, dec, field.SourceMapResultID, "field typedef source map")
		if err != nil {
			return nil, err
		}
		decoded.SourceMap = dagql.NonNull(sourceMap)
	}
	return decoded, nil
}

func encodePersistedInterfaceTypeDef(enc *dagql.PersistEncodeContext, iface *InterfaceTypeDef) (*persistedInterfaceTypeDef, error) {
	if iface == nil {
		return nil, nil
	}
	payload := &persistedInterfaceTypeDef{
		Name:              iface.Name,
		Description:       iface.Description,
		SourceModuleName:  iface.SourceModuleName,
		OriginalName:      iface.OriginalName,
		FunctionResultIDs: make([]uint64, 0, len(iface.Functions)),
	}
	if iface.SourceMap.Valid && iface.SourceMap.Value.Self() != nil {
		sourceMapID, err := encodePersistedObjectRef(enc, iface.SourceMap.Value, "interface typedef source map")
		if err != nil {
			return nil, err
		}
		payload.SourceMapResultID = sourceMapID
	}
	for _, fn := range iface.Functions {
		fnID, err := encodePersistedObjectRef(enc, fn, "interface typedef function")
		if err != nil {
			return nil, err
		}
		payload.FunctionResultIDs = append(payload.FunctionResultIDs, fnID)
	}
	return payload, nil
}

//nolint:dupl // symmetric with decodePersistedEnumTypeDef; each typedef kind rehydrates its own fields
func decodePersistedInterfaceTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, iface *persistedInterfaceTypeDef) (*InterfaceTypeDef, error) {
	if iface == nil {
		return nil, nil
	}
	decoded := &InterfaceTypeDef{
		Name:             iface.Name,
		Description:      iface.Description,
		SourceModuleName: iface.SourceModuleName,
		OriginalName:     iface.OriginalName,
		Functions:        make(dagql.ObjectResultArray[*Function], 0, len(iface.FunctionResultIDs)),
	}
	if iface.SourceMapResultID != 0 {
		sourceMap, err := loadPersistedObjectResultByResultID[*SourceMap](ctx, dec, iface.SourceMapResultID, "interface typedef source map")
		if err != nil {
			return nil, err
		}
		decoded.SourceMap = dagql.NonNull(sourceMap)
	}
	for _, fnID := range iface.FunctionResultIDs {
		fn, err := loadPersistedObjectResultByResultID[*Function](ctx, dec, fnID, "interface typedef function")
		if err != nil {
			return nil, err
		}
		decoded.Functions = append(decoded.Functions, fn)
	}
	return decoded, nil
}

func encodePersistedScalarTypeDef(typeDef *ScalarTypeDef) *persistedScalarTypeDef {
	if typeDef == nil {
		return nil
	}
	return &persistedScalarTypeDef{
		Name:             typeDef.Name,
		Description:      typeDef.Description,
		OriginalName:     typeDef.OriginalName,
		SourceModuleName: typeDef.SourceModuleName,
	}
}

func decodePersistedScalarTypeDef(typeDef *persistedScalarTypeDef) *ScalarTypeDef {
	if typeDef == nil {
		return nil
	}
	return &ScalarTypeDef{
		Name:             typeDef.Name,
		Description:      typeDef.Description,
		OriginalName:     typeDef.OriginalName,
		SourceModuleName: typeDef.SourceModuleName,
	}
}

func encodePersistedListTypeDef(enc *dagql.PersistEncodeContext, typeDef *ListTypeDef) (*persistedListTypeDef, error) {
	if typeDef == nil {
		return nil, nil
	}
	elementTypeDefID, err := encodePersistedObjectRef(enc, typeDef.ElementTypeDef, "list typedef element type")
	if err != nil {
		return nil, err
	}
	return &persistedListTypeDef{
		ElementTypeDefResultID: elementTypeDefID,
	}, nil
}

func decodePersistedListTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, typeDef *persistedListTypeDef) (*ListTypeDef, error) {
	if typeDef == nil {
		return nil, nil
	}
	elementTypeDef, err := loadPersistedObjectResultByResultID[*TypeDef](ctx, dec, typeDef.ElementTypeDefResultID, "list typedef element type")
	if err != nil {
		return nil, err
	}
	return &ListTypeDef{
		ElementTypeDef: elementTypeDef,
	}, nil
}

func encodePersistedInputTypeDef(enc *dagql.PersistEncodeContext, typeDef *InputTypeDef) (*persistedInputTypeDef, error) {
	if typeDef == nil {
		return nil, nil
	}
	payload := &persistedInputTypeDef{
		Name:           typeDef.Name,
		FieldResultIDs: make([]uint64, 0, len(typeDef.Fields)),
	}
	for _, field := range typeDef.Fields {
		fieldID, err := encodePersistedObjectRef(enc, field, "input typedef field")
		if err != nil {
			return nil, err
		}
		payload.FieldResultIDs = append(payload.FieldResultIDs, fieldID)
	}
	return payload, nil
}

func decodePersistedInputTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, typeDef *persistedInputTypeDef) (*InputTypeDef, error) {
	if typeDef == nil {
		return nil, nil
	}
	decoded := &InputTypeDef{
		Name:   typeDef.Name,
		Fields: make(dagql.ObjectResultArray[*FieldTypeDef], 0, len(typeDef.FieldResultIDs)),
	}
	for _, fieldID := range typeDef.FieldResultIDs {
		field, err := loadPersistedObjectResultByResultID[*FieldTypeDef](ctx, dec, fieldID, "input typedef field")
		if err != nil {
			return nil, err
		}
		decoded.Fields = append(decoded.Fields, field)
	}
	return decoded, nil
}

func encodePersistedEnumTypeDef(enc *dagql.PersistEncodeContext, enum *EnumTypeDef) (*persistedEnumTypeDef, error) {
	if enum == nil {
		return nil, nil
	}
	payload := &persistedEnumTypeDef{
		Name:             enum.Name,
		Description:      enum.Description,
		SourceModuleName: enum.SourceModuleName,
		OriginalName:     enum.OriginalName,
		MemberResultIDs:  make([]uint64, 0, len(enum.Members)),
	}
	if enum.SourceMap.Valid && enum.SourceMap.Value.Self() != nil {
		sourceMapID, err := encodePersistedObjectRef(enc, enum.SourceMap.Value, "enum typedef source map")
		if err != nil {
			return nil, err
		}
		payload.SourceMapResultID = sourceMapID
	}
	for _, member := range enum.Members {
		memberID, err := encodePersistedObjectRef(enc, member, "enum typedef member")
		if err != nil {
			return nil, err
		}
		payload.MemberResultIDs = append(payload.MemberResultIDs, memberID)
	}
	return payload, nil
}

//nolint:dupl // symmetric with decodePersistedInterfaceTypeDef; each typedef kind rehydrates its own fields
func decodePersistedEnumTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, enum *persistedEnumTypeDef) (*EnumTypeDef, error) {
	if enum == nil {
		return nil, nil
	}
	decoded := &EnumTypeDef{
		Name:             enum.Name,
		Description:      enum.Description,
		SourceModuleName: enum.SourceModuleName,
		OriginalName:     enum.OriginalName,
		Members:          make(dagql.ObjectResultArray[*EnumMemberTypeDef], 0, len(enum.MemberResultIDs)),
	}
	if enum.SourceMapResultID != 0 {
		sourceMap, err := loadPersistedObjectResultByResultID[*SourceMap](ctx, dec, enum.SourceMapResultID, "enum typedef source map")
		if err != nil {
			return nil, err
		}
		decoded.SourceMap = dagql.NonNull(sourceMap)
	}
	for _, memberID := range enum.MemberResultIDs {
		member, err := loadPersistedObjectResultByResultID[*EnumMemberTypeDef](ctx, dec, memberID, "enum typedef member")
		if err != nil {
			return nil, err
		}
		decoded.Members = append(decoded.Members, member)
	}
	return decoded, nil
}

func encodePersistedEnumMemberTypeDef(enc *dagql.PersistEncodeContext, member *EnumMemberTypeDef) (*persistedEnumMemberTypeDef, error) {
	if member == nil {
		return nil, nil
	}
	payload := &persistedEnumMemberTypeDef{
		Name:         member.Name,
		Value:        member.Value,
		Description:  member.Description,
		Deprecated:   member.Deprecated,
		OriginalName: member.OriginalName,
	}
	if member.SourceMap.Valid && member.SourceMap.Value.Self() != nil {
		sourceMapID, err := encodePersistedObjectRef(enc, member.SourceMap.Value, "enum member source map")
		if err != nil {
			return nil, err
		}
		payload.SourceMapResultID = sourceMapID
	}
	return payload, nil
}

func decodePersistedEnumMemberTypeDef(ctx context.Context, dec *dagql.PersistDecodeContext, member *persistedEnumMemberTypeDef) (*EnumMemberTypeDef, error) {
	if member == nil {
		return nil, nil
	}
	decoded := &EnumMemberTypeDef{
		Name:         member.Name,
		Value:        member.Value,
		Description:  member.Description,
		Deprecated:   member.Deprecated,
		OriginalName: member.OriginalName,
	}
	if member.SourceMapResultID != 0 {
		sourceMap, err := loadPersistedObjectResultByResultID[*SourceMap](ctx, dec, member.SourceMapResultID, "enum member source map")
		if err != nil {
			return nil, err
		}
		decoded.SourceMap = dagql.NonNull(sourceMap)
	}
	return decoded, nil
}
