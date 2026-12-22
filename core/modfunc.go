package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/dagger/dagger/internal/buildkit/util/bklog"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	telemetry "github.com/dagger/otel-go"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"

	"github.com/dagger/dagger/analytics"
	"github.com/dagger/dagger/core/internal/legacyref"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/slog"
)

const MinFunctionCacheTTLSeconds = 1

// declaredClientsInput puts a module's declared local clients into the cache
// identity of its function calls. The module serves them at run time, after
// the cache lookup, so nothing else in the key changes when they do.
const declaredClientsInput = "declaredClients"

// declaredGitClientsInput puts the git clients a module's governing config
// declares into the cache identity of its function calls. They decide whether
// its code may borrow the session's git credentials, and the config can sit
// outside the module's source.
const declaredGitClientsInput = "declaredGitClients"

// schemaOverlayInput keys a call on the objects that the schema overlay
// resolves for the args it omits. Those objects reach the function as resolver
// inputs, not as args of the call, so the caller cannot load them from its ID.
const schemaOverlayInput = "schemaOverlay"

// mainClientInput keys a call on the main client, under which the schema
// overlay resolves its objects: a call may resolve them in an inner call that
// its own key does not see.
const mainClientInput = "schemaOverlayMainClient"

func init() {
	dagql.SessionScopedInput(mainClientInput)
}

type ModuleFunction struct {
	mod    dagql.ObjectResult[*Module]
	objDef *ObjectTypeDef // may be nil for special functions like the module definition function call

	metadata   *Function
	returnType ModType
	args       map[string]*UserModFunctionArg
}

var _ Callable = &ModuleFunction{}

type UserModFunctionArg struct {
	metadata *FunctionArg
	modType  ModType
}

func NewModFunction(
	ctx context.Context,
	mod dagql.ObjectResult[*Module],
	objDef *ObjectTypeDef,
	metadata *Function,
) (*ModuleFunction, error) {
	modInst := NewUserMod(mod)
	authoredReturnType := metadata.ReturnType
	if metadata.AuthoredReturnType.Self() != nil {
		authoredReturnType = metadata.AuthoredReturnType
	}
	returnType, ok, err := modInst.ModTypeFor(ctx, authoredReturnType.Self(), true)
	if err != nil {
		return nil, fmt.Errorf("get mod type for function %q return type: %w", metadata.Name, err)
	}
	if !ok {
		return nil, fmt.Errorf("find mod type for function %q return type: %q", metadata.Name, metadata.ReturnType.Self().ToType())
	}

	argTypes := make(map[string]*UserModFunctionArg, len(metadata.Args))
	for _, argMetadataRes := range metadata.Args {
		argMetadata := argMetadataRes.Self()
		argModType, ok, err := modInst.ModTypeFor(ctx, argMetadata.TypeDef.Self(), true)
		if err != nil {
			return nil, fmt.Errorf("get mod type for function %q arg %q type: %w", metadata.Name, argMetadata.Name, err)
		}
		if !ok {
			return nil, fmt.Errorf("find mod type for function %q arg %q type: %q", metadata.Name, argMetadata.Name, argMetadata.TypeDef.Self().ToType())
		}
		argTypes[argMetadata.Name] = &UserModFunctionArg{
			metadata: argMetadata,
			modType:  argModType,
		}
	}

	return &ModuleFunction{
		mod:        mod,
		objDef:     objDef,
		metadata:   metadata,
		returnType: returnType,
		args:       argTypes,
	}, nil
}

type CallOpts struct {
	Inputs         []CallInput
	ParentTyped    dagql.AnyResult
	ParentFields   map[string]any
	SkipSelfSchema bool
	Server         *dagql.Server
}

type CallInput struct {
	Name  string
	Value dagql.Typed
}

func (fn *ModuleFunction) recordCall(ctx context.Context) {
	mod := fn.mod.Self()
	if fn.metadata.Name == "" {
		return
	}
	props := map[string]string{
		"target_function": fn.metadata.Name,
	}
	moduleAnalyticsProps(mod, "target_", props)
	query, err := CurrentQuery(ctx)
	if err != nil {
		slog.Error("get current query for module call analytics", "err", err)
		return
	}
	if caller, err := query.CurrentModule(ctx); err == nil {
		props["caller_type"] = "module"
		moduleAnalyticsProps(caller.Self(), "caller_", props)
	} else if dagql.IsInternal(ctx) {
		props["caller_type"] = "internal"
	} else {
		props["caller_type"] = "direct"
	}
	analytics.Ctx(ctx).Capture(ctx, "module_call", props)
}

func (fn *ModuleFunction) cacheImplicitInputs() []dagql.ImplicitInput {
	if fn == nil || fn.mod.Self() == nil || fn.metadata == nil {
		return nil
	}

	// A function body can read the engine's default platform, directly or by
	// running on the engine, so its result is scoped by that platform: an
	// engine of another platform must not be served it.
	implicitInputs := []dagql.ImplicitInput{EngineDefaultPlatformImplicitInput}
	cachePolicy := fn.metadata.derivedCachePolicy(fn.mod.Self())
	switch cachePolicy {
	case FunctionCachePolicyNever:
		implicitInputs = append(implicitInputs, dagql.PerCallInput)
	case FunctionCachePolicyPerSession:
		implicitInputs = append(implicitInputs, dagql.PerSessionInput)
	}

	return implicitInputs
}

func (fn *ModuleFunction) explicitCacheTTLSeconds() int64 {
	if fn.metadata.derivedCachePolicy(fn.mod.Self()) != FunctionCachePolicyDefault || !fn.metadata.CacheTTLSeconds.Valid {
		return 0
	}
	return fn.metadata.CacheTTLSeconds.Value.Int64()
}

// cachePolicyNever reports whether an installed field has cache policy Never,
// reading back what cacheImplicitInputs recorded: dagql.PerCallInput, which
// makes every call a fresh evaluation.
func cachePolicyNever(spec dagql.FieldSpec) bool {
	return slices.ContainsFunc(spec.ImplicitInputs, func(input dagql.ImplicitInput) bool {
		return input.Name == dagql.PerCallInput.Name
	})
}

// setCallInputs sets the call inputs for the function call.
//
// It first loads the argument set by the user.
// Then the default values.
// Finally the contextual arguments.
func (fn *ModuleFunction) setCallInputs(ctx context.Context, opts *CallOpts) ([]*FunctionCallArgValue, error) {
	callInputs := make([]*FunctionCallArgValue, len(opts.Inputs))
	hasArg := map[string]bool{}
	// Core enum values are spelled as the module's own schema spells them.
	ctx = fn.mod.Self().contextWithSDKView(ctx)

	for i, input := range opts.Inputs {
		arg, ok := fn.lookupArg(input.Name)
		if !ok {
			return nil, fmt.Errorf("find arg %q", input.Name)
		}

		name := arg.metadata.OriginalName

		var (
			converted any
			err       error
		)
		if fn.mod.Self().receivesObjectIDs() {
			converted, err = sdkInputWithObjectIDs(ctx, fn.mod, arg.modType, input.Value)
		} else {
			converted, err = arg.modType.ConvertToSDKInput(ctx, input.Value)
		}
		if err != nil {
			return nil, fmt.Errorf("convert arg %q: %w", input.Name, err)
		}

		if len(arg.metadata.Ignore) > 0 && !arg.metadata.isContextual() { // contextual args already have ignore applied
			converted, err = fn.applyIgnoreOnDir(ctx, opts.Server, arg.metadata, converted)
			if err != nil {
				return nil, fmt.Errorf("apply ignore pattern on arg %q: %w", input.Name, err)
			}
		}

		encoded, err := json.Marshal(converted)
		if err != nil {
			return nil, fmt.Errorf("marshal arg %q: %w", input.Name, err)
		}

		callInputs[i] = &FunctionCallArgValue{
			Name:  name,
			Value: encoded,
		}

		hasArg[name] = true
	}

	// Load default value
	for _, argRes := range fn.metadata.Args {
		arg := argRes.Self()
		name := arg.OriginalName
		if hasArg[name] {
			continue
		}
		userDefault, hasUserDefault, err := fn.UserDefault(ctx, arg.Name)
		if err != nil {
			return nil, fmt.Errorf("load user defaults for function %q: %w", fn.metadata.Name, err)
		}
		hasModuleDefault := (arg.DefaultValue != nil)

		overlayValue, hasOverlayDefault := fn.schemaOverlayDefault(arg)

		var defaultInput *FunctionCallArgValue
		if hasUserDefault || hasOverlayDefault {
			// 1. User-defined user default, then the schema overlay's
			var userDefaultInput *FunctionCallArgValue
			if hasUserDefault {
				userDefaultInput, err = fn.sdkDefaultInput(ctx, userDefault)
			} else {
				userDefaultInput, err = fn.schemaOverlayInput(ctx, arg, overlayValue)
			}
			if err != nil {
				return nil, err
			}
			defaultInput = userDefaultInput
		} else if hasModuleDefault {
			// 2. Module-defined default
			defaultInput = &FunctionCallArgValue{
				Name:  name,
				Value: arg.DefaultValue,
			}
		} else {
			// 3. No default. moving on
			continue
		}
		callInputs = append(callInputs, defaultInput)
		hasArg[name] = true
	}
	return callInputs, nil
}

// Load the user defaults for this function, and apply them to the function's
// typedefs. This makes the user defaults visible in typedef introspection.
// It does not affect applying user defaults *at function call*
func (fn *ModuleFunction) mergeUserDefaultsTypeDefs(ctx context.Context) error {
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return fmt.Errorf("current dagql server: %w", err)
	}
	updatedMetadata := fn.metadata
	for argName, arg := range fn.args {
		// A client's schema never holds a setting's value.
		if fn.metadata.Name == "" && fn.mod.Self().isClientSetting(arg.metadata) {
			continue
		}
		argDefault, ok, err := fn.UserDefault(ctx, argName)
		if err != nil {
			return fmt.Errorf("load user default for %s.%s: %w", fn.mod.Self().NameField, fn.metadata.Name, err)
		}
		if !ok {
			continue
		}
		uiFnName := fn.mod.Self().Name()
		if fn.metadata.Name != "" {
			uiFnName += "." + fn.metadata.Name
		}
		if argDefault.dotEnv {
			console(ctx, "user default: %s(%s)", uiFnName, argName)
		}
		currentArgRes, ok := updatedMetadata.LookupArg(argName)
		if !ok {
			return fmt.Errorf("find function arg %q on %s", argName, uiFnName)
		}
		updatedArgRes := currentArgRes
		argTypeDef := currentArgRes.Self().TypeDef.Self()
		if argDefault.IsObject() || (argDefault.IsList() &&
			argTypeDef != nil &&
			argTypeDef.Kind == TypeDefKindList &&
			argTypeDef.AsList.Valid &&
			argTypeDef.AsList.Value.Self() != nil &&
			argTypeDef.AsList.Value.Self().ElementTypeDef.Self() != nil &&
			argTypeDef.AsList.Value.Self().ElementTypeDef.Self().Kind == TypeDefKindObject) {
			var optionalType dagql.ObjectResult[*TypeDef]
			if err := dag.Select(ctx, currentArgRes.Self().TypeDef, &optionalType, dagql.Selector{
				Field: "withOptional",
				Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(true)}},
			}); err != nil {
				return fmt.Errorf("optionalize user-default arg %q: %w", argName, err)
			}
			if optionalType.Self().Optional && !currentArgRes.Self().TypeDef.Self().Optional {
				optionalTypeID, err := optionalType.ID()
				if err != nil {
					return fmt.Errorf("resolve optional type ID for user default arg %q: %w", argName, err)
				}
				if err := dag.Select(ctx, currentArgRes, &updatedArgRes, dagql.Selector{
					Field: "__withTypeDef",
					Args:  []dagql.NamedInput{{Name: "typeDef", Value: dagql.NewID[*TypeDef](optionalTypeID)}},
				}); err != nil {
					return fmt.Errorf("update function arg %q type def: %w", argName, err)
				}
			}
		} else {
			defaultJSON, err := argDefault.UserDefaultPrimitive.JSONValue()
			if err != nil {
				return err
			}
			if err := dag.Select(ctx, currentArgRes, &updatedArgRes, dagql.Selector{
				Field: "__withDefaultValue",
				Args:  []dagql.NamedInput{{Name: "defaultValue", Value: defaultJSON}},
			}); err != nil {
				return fmt.Errorf("update function arg %q default value: %w", argName, err)
			}
		}
		updatedMetadata = updatedMetadata.WithArg(updatedArgRes)
		arg.metadata = updatedArgRes.Self()
	}
	fn.metadata = updatedMetadata
	return nil
}

// Print text directly on the user's console
func console(ctx context.Context, msg string, args ...any) {
	if !strings.HasSuffix(msg, "\n") {
		msg += "\n"
	}
	fmt.Fprintf(telemetry.GlobalWriter(ctx, ""), msg, args...)
}

// A user-defined default value that is a primitive type (not an object)
// Unlike default objects, it can be safely manipulated without making
// nested dagql query
type UserDefaultPrimitive struct {
	Function  *ModuleFunction
	Arg       *FunctionArg
	UserInput string
}

func (udp *UserDefaultPrimitive) JSONValue() (JSON, error) {
	value, err := udp.Value()
	if err != nil {
		return nil, err
	}
	if jsonValue, ok := value.(JSON); ok {
		return jsonValue, nil
	}
	jsonValue, err := json.Marshal(value)
	if err != nil {
		return nil, udp.errorf(err, "marshal to json")
	}
	return JSON(jsonValue), nil
}

func (udp *UserDefaultPrimitive) CallInput() (*FunctionCallArgValue, error) {
	jsonValue, err := udp.JSONValue()
	if err != nil {
		return nil, udp.errorf(err, "get json value")
	}
	return &FunctionCallArgValue{
		Name:  udp.Arg.Name,
		Value: jsonValue,
	}, nil
}

func (udp *UserDefaultPrimitive) Value() (any, error) {
	value, err := udp.Function.mod.Self().userInputPrimitive(udp.Arg.TypeDef.Self(), udp.UserInput)
	if err != nil {
		return nil, udp.errorf(nil, "%v", err)
	}
	return value, nil
}

// UserInputValue parses userInput, a user default for an argument of
// typeDef, as the argument gets it: an object stays an address, and an
// object list becomes a list of addresses.
func (mod *Module) UserInputValue(typeDef *TypeDef, userInput string) (any, error) {
	switch {
	case typeDef.Kind == TypeDefKindObject:
		return userInput, nil
	case isObjectListTypeDef(typeDef):
		return userInputElements(userInput), nil
	}
	return mod.userInputPrimitive(typeDef, userInput)
}

func (mod *Module) userInputPrimitive(typeDef *TypeDef, userInput string) (any, error) {
	rawInput := userInput
	userInput, err := mod.enumUserInput(typeDef, userInput)
	if err != nil {
		return nil, fmt.Errorf("invalid enum member: %w", err)
	}
	switch typeDef.Kind {
	case TypeDefKindString, TypeDefKindEnum:
		return userInput, nil
	case TypeDefKindList:
		if list, ok := jsonListElements(userInput); ok {
			return list, nil
		}
		return strings.Split(userInput, ","), nil
	case TypeDefKindInteger:
		v, err := strconv.Atoi(rawInput)
		if err != nil {
			return nil, fmt.Errorf("parse as integer: %w", err)
		}
		return v, nil
	case TypeDefKindObject:
		return nil, fmt.Errorf("can't get primitive value from object default value")
	}
	// Default: interpret user input as raw JSON
	if v := []byte(rawInput); json.Valid(v) {
		return JSON(v), nil
	}
	return nil, fmt.Errorf("not valid JSON: '%s'", rawInput)
}

// userInputElements splits userInput, a user default for a list of objects,
// into the addresses of its elements.
func userInputElements(userInput string) []string {
	var elements []string
	if list, ok := jsonListElements(userInput); ok {
		for _, item := range list {
			elements = append(elements, fmt.Sprint(item))
		}
	} else {
		elements = strings.Split(userInput, ",")
	}
	for i, elem := range elements {
		elements[i] = strings.TrimSpace(elem)
	}
	return elements
}

func (udp *UserDefaultPrimitive) errorf(err error, msg string, args ...any) error {
	fullMessage := fmt.Sprintf("user defaults %s.%s(%s=...): %s",
		udp.Function.mod.Self().Name(),
		udp.Function.metadata.Name,
		udp.Arg.Name,
		fmt.Sprintf(msg, args...),
	)
	if err == nil {
		return errors.New(fullMessage)
	}
	return fmt.Errorf("%s: %w", fullMessage, err)
}

func (udp *UserDefaultPrimitive) DagqlInput() (dagql.Input, error) {
	value, err := udp.Value()
	if err != nil {
		return nil, err
	}
	typeDef := udp.Arg.TypeDef.Self().WithOptional(true)
	return typeDef.ToInput().Decoder().DecodeInput(value)
}

func (fn *ModuleFunction) newUserDefault(arg *FunctionArg, userInput string) *UserDefault {
	return &UserDefault{
		UserDefaultPrimitive: UserDefaultPrimitive{
			Function:  fn,
			Arg:       arg,
			UserInput: userInput,
		},
	}
}

// Both calls and workspace doctor must identify the key as it was written.
func (fn *ModuleFunction) settingDefault(arg *FunctionArg, key string, value any) *UserDefault {
	ud := fn.newUserDefault(arg, configValueToString(value))
	ud.settingKey = key
	return ud
}

type UserDefault struct {
	UserDefaultPrimitive
	settingKey string
	dotEnv     bool
}

func (ud *UserDefault) DisplayInput() string {
	if ud.IsPlaintextSecret() {
		return "*****"
	}
	return fmt.Sprintf("%q", ud.UserInput)
}

func (ud *UserDefault) IsPlaintextSecret() bool {
	typeDef := ud.Arg.TypeDef.Self()
	return typeDef != nil &&
		typeDef.Kind == TypeDefKindObject &&
		typeDef.AsObject.Valid &&
		typeDef.AsObject.Value.Self() != nil &&
		typeDef.AsObject.Value.Self().Name == "Secret" &&
		!strings.Contains(ud.UserInput, "://")
}

func (ud *UserDefault) IsObject() bool {
	return ud.Arg.TypeDef.Self().Kind == TypeDefKindObject
}

func (ud *UserDefault) IsList() bool {
	return ud.Arg.TypeDef.Self().Kind == TypeDefKindList
}

func (ud *UserDefault) CallInput(ctx context.Context) (*FunctionCallArgValue, error) {
	if !ud.IsObject() &&
		(!ud.IsList() ||
			!ud.Arg.TypeDef.Self().AsList.Valid ||
			ud.Arg.TypeDef.Self().AsList.Value.Self() == nil ||
			ud.Arg.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self() == nil ||
			ud.Arg.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self().Kind != TypeDefKindObject) {
		return ud.UserDefaultPrimitive.CallInput()
	}
	value, err := ud.Value(ctx)
	if err != nil {
		return nil, err
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil, ud.errorf(err, "marshal object default")
	}
	return &FunctionCallArgValue{
		Name:  ud.Arg.Name,
		Value: encoded,
	}, nil
}

func (ud *UserDefault) Value(ctx context.Context) (any, error) {
	if !ud.IsObject() && !ud.IsList() {
		return ud.UserDefaultPrimitive.Value()
	}
	// List of non-object elements (e.g. []string) is handled by the primitive path
	if ud.IsList() &&
		ud.Arg.TypeDef.Self().AsList.Valid &&
		ud.Arg.TypeDef.Self().AsList.Value.Self() != nil &&
		ud.Arg.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self() != nil &&
		ud.Arg.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self().Kind != TypeDefKindObject {
		return ud.UserDefaultPrimitive.Value()
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, fmt.Errorf("get current query: %w", err)
	}
	mainClient, err := query.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return nil, fmt.Errorf("access main client: %w", err)
	}
	mainCtx := engine.ContextWithClientMetadata(ctx, mainClient)
	// Module settings belong to the caller's workspace.
	servedDeps, err := query.Server.CurrentServedDeps(mainCtx)
	if err != nil {
		return nil, fmt.Errorf("get main client served deps: %w", err)
	}
	srv, err := servedDeps.Schema(mainCtx)
	if err != nil {
		return nil, fmt.Errorf("get main client schema: %w", err)
	}

	var messages legacyref.Messages
	var ws *Workspace
	resolveOne := func(userInput, typename string) (any, error) {
		addr, err := resolveUserAddress(mainCtx, srv, userInput)
		if err != nil {
			return nil, ud.errorf(err, "resolve address")
		}
		lookupCtx := mainCtx
		var ref *legacyref.Reference
		if ud.settingKey != "" {
			lookupCtx, ref = legacyref.ForSetting(mainCtx, userInput)
		}
		var result dagql.AnyObjectResult
		if err := srv.Select(lookupCtx, addr, &result,
			dagql.Selector{
				// The field of the address object that yields a core type
				// (Secret gives secret, GitRef gives gitRef): core names are
				// hand-written, not module names, so this keeps the rules it
				// always had.
				Field: LegacyNamer.FieldName(typename),
			},
		); err != nil {
			return nil, ud.errorf(err, "resolve object (%q)", typename)
		}

		if bound := addr.Self().BoundWorkspace; ref != nil && bound.Self() != nil {
			ws = bound.Self()
			messages.Add(mainCtx, bound, ws.Address, typename, ref)
		}

		id, err := result.Select(mainCtx, srv, dagql.Selector{
			Field: "id",
		})
		if err != nil {
			return nil, ud.errorf(err, "get object ID")
		}
		return id.Unwrap(), nil
	}

	if ud.IsList() {
		// "Secret" -> "secret", "GitRef" -> "gitRef", etc (from the element type)
		typename := ud.Arg.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self().ToType().Name()
		elements := userInputElements(ud.UserInput)
		ids := make([]any, 0, len(elements))
		for _, elem := range elements {
			id, err := resolveOne(elem, typename)
			if err != nil {
				return nil, err
			}
			ids = append(ids, id)
		}
		ud.warnSetting(mainCtx, ws, messages)
		return ids, nil
	}

	// "Secret" -> "secret", "GitRef" -> "gitRef", etc
	typename := ud.Arg.TypeDef.Self().ToType().Name()
	id, err := resolveOne(ud.UserInput, typename)
	if err == nil {
		ud.warnSetting(mainCtx, ws, messages)
	}
	return id, err
}

func (ud *UserDefault) warnSetting(ctx context.Context, ws *Workspace, messages legacyref.Messages) {
	if len(messages) == 0 {
		return
	}
	// The workspace owner supplies the config. The caller gets the warning.
	var data []byte
	env := ws.SelectedEnv()
	if owner, err := WorkspaceClientContext(ctx, ws); err == nil {
		env, _ = ws.ConfigEnvironment(owner)
		if ws.ConfigFile != "" {
			data, _ = ws.ReadConfigFile(owner, ws.ConfigFile)
		}
	}
	source := workspace.FindSettingSource(data, ws.UserConfigOverlay(), env, ud.Function.mod.Self().Name(), ud.settingKey)
	location := settingLocation(ws.ConfigFile, source, ud.UserInput)
	messages.Warn(ctx, ws.Address, ws.ConfigFile, source, location)
}

func settingLocation(filename string, source workspace.SettingSource, value string) string {
	if source.User {
		return "user config: " + source.Path
	}
	// An include or an edit may have supplied a different value.
	if source.Line > 0 && configValueToString(source.Value) == value {
		return fmt.Sprintf("%s:%d", filename, source.Line)
	}
	return source.Path
}

func (ud *UserDefault) DagqlID(ctx context.Context) (dagql.Input, error) {
	if !ud.IsObject() && !ud.IsList() {
		return nil, ud.errorf(nil, "DagqlID(): primitive type has no ID")
	}
	value, err := ud.Value(ctx)
	if err != nil {
		return nil, ud.errorf(err, "DagqlInput(): decode value")
	}
	// Object case: single ID
	if id, isID := value.(dagql.IDType); isID {
		return id, nil
	}
	// List of objects case: build a DynamicArrayInput from the resolved IDs
	if ids, isList := value.([]any); isList {
		arr := dagql.DynamicArrayInput{
			Elem: ud.Arg.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self().ToInput(),
		}
		for _, rawID := range ids {
			input, ok := rawID.(dagql.Input)
			if !ok {
				return nil, ud.errorf(nil, "DagqlID(): list element is not an input: %T", rawID)
			}
			arr.Values = append(arr.Values, input)
		}
		return arr, nil
	}
	return nil, ud.errorf(nil, "DagqlID(): not an id: %q", value)
}

func (ud *UserDefault) String() string {
	fn := ud.Function
	s := fn.mod.Self().Name()
	if fnName := fn.metadata.Name; fnName != "" {
		s += ("." + fnName)
	}
	s += fmt.Sprintf("(%s=%q)", ud.Arg.Name, ud.UserInput)
	return s
}

// Lookup a user default for this function
func (fn *ModuleFunction) UserDefault(ctx context.Context, argName string) (*UserDefault, bool, error) {
	// Lookup the argument typedef
	arg, ok := fn.metadata.LookupArg(argName)
	if !ok {
		return nil, false, fmt.Errorf("lookup default: function %q has no argument %q", fn.metadata.Name, argName)
	}

	isConstructor := fn.metadata.Name == ""

	// PATH A: Workspace config (constructor only, no EnvFile)
	if fn.mod.Self().WorkspaceConfig != nil && isConstructor {
		key, val, ok := lookupConfigCaseInsensitive(fn.mod.Self().WorkspaceConfig, arg.Self().OriginalName, arg.Self().Name)
		// env:// settings are the caller's, so DynamicInputsForCall sets them.
		if _, isEnv := envSettingName(arg.Self(), val); ok && !isEnv {
			return fn.settingDefault(arg.Self(), key, val), true, nil
		}
		// Not in workspace config — only fall through to .env if enabled
		if !fn.mod.Self().DefaultsFromDotEnv {
			return nil, false, nil
		}
	}

	// Discover whether this function has any defaults before acquiring the
	// caller's host metadata. Empty namespaces cannot expand environment values,
	// and schema installation visits this path once for every argument.
	defaults, err := fn.UserDefaults(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("lookup defaults for function %q: %w", fn.metadata.Name, err)
	}
	if len(defaults.Environ) == 0 {
		return nil, false, nil
	}

	// PATH B: existing .env pipeline (completely unchanged)
	// We need access to the main client's context for resolving system env variables
	// (otherwise we may resolve them in the module container's context)
	// so we upgrade the context to the main client.
	query, err := CurrentQuery(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("get current query: %w", err)
	}
	mainClient, err := query.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return nil, false, fmt.Errorf("access main client: %w", err)
	}
	mainCtx := engine.ContextWithClientMetadata(ctx, mainClient)
	userInput, ok, err := defaults.LookupCaseInsensitive(mainCtx, arg.Self().Name)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return nil, false, nil
	}
	ud := fn.newUserDefault(arg.Self(), userInput)
	ud.dotEnv = true
	return ud, true, nil
}

func (fn *ModuleFunction) UserDefaults(ctx context.Context) (*EnvFile, error) {
	objDefaults, err := fn.mod.Self().ObjectUserDefaults(ctx, fn.objDef.OriginalName)
	if err != nil {
		return nil, err
	}
	isConstructor := (fn.metadata.Name == "")
	if isConstructor {
		return objDefaults, nil
	}
	return objDefaults.Namespace(ctx, fn.metadata.OriginalName)
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func (fn *ModuleFunction) DynamicInputsForCall(
	ctx context.Context,
	parent dagql.AnyResult,
	args map[string]dagql.Input,
	view call.View,
	req *dagql.CallRequest,
) error {
	// The agent spawn is composing is deliberately NOT stamped here: it is a
	// fresh random handle per spawn, so recording it would make every module
	// call made during composition (tool constructors, helpers) miss the cache
	// on every spawn. Lineage instead follows execution (see
	// WithComposingAgent): a spawn that runs during composition gets the
	// composing agent as parent, while a cache-hit call that spawned when it
	// first ran is not re-run and keeps naming that first child.
	agentConcurrencyKey(ctx, req)
	var ctxArgs []*FunctionArg
	var workspaceArgs []*FunctionArg
	var envArgs []*FunctionArg
	var userDefaults []*UserDefault
	// resolverDefaults reach the function but not the call's ID, from which
	// a client could load them.
	var resolverDefaults []*UserDefault

	// The decoded args map includes schema defaults, but the call ID only
	// contains arguments the caller explicitly provided. Use the call ID so
	// .env user defaults can still override schema defaults like Python "= None".
	explicitArgs := map[string]bool{}
	for _, idArg := range req.Args {
		explicitArgs[idArg.Name] = true
	}

	for _, argMetadataRes := range fn.metadata.Args {
		argMetadata := argMetadataRes.Self()
		if explicitArgs[argMetadata.Name] {
			if opt, ok := args[argMetadata.Name].(dagql.Derefable); ok && fn.servedOptional(argMetadata) {
				if _, present := opt.Deref(); !present {
					return fmt.Errorf("argument %q cannot be null: omit it to get the workspace's value", argMetadata.Name)
				}
			}
			// was explicitly set by the user, skip
			continue
		}
		if _, ok := fn.envSetting(argMetadata); ok {
			envArgs = append(envArgs, argMetadata)
			continue
		}
		if argMetadata.TypeDef.Self().Kind != TypeDefKindObject &&
			(argMetadata.TypeDef.Self().Kind != TypeDefKindList ||
				!argMetadata.TypeDef.Self().AsList.Valid ||
				argMetadata.TypeDef.Self().AsList.Value.Self() == nil ||
				argMetadata.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self() == nil ||
				argMetadata.TypeDef.Self().AsList.Value.Self().ElementTypeDef.Self().Kind != TypeDefKindObject) {
			// Only default objects need processing at this time.
			// Primitive default values were already processes earlier
			//  in the flow.
			// This applies to both types of object defaults:
			//  1) "contextual args" from `defaultPath` annotations
			//  2) "user defaults" from user-defined .env
			//  3) "workspace args" that are automatically injected
			continue
		}
		userDefault, hasUserDefault, err := fn.UserDefault(ctx, argMetadata.Name)
		if err != nil {
			return fmt.Errorf("%s.%s(%s=): load user default: %w",
				fn.mod.Self().Name(),
				fn.metadata.Name,
				argMetadata.Name,
				err,
			)
		}
		if hasUserDefault && fn.metadata.Name == "" && fn.mod.Self().isClientSetting(argMetadata) {
			resolverDefaults = append(resolverDefaults, userDefault)
		} else if hasUserDefault {
			userDefaults = append(userDefaults, userDefault)
		} else if value, ok := fn.schemaOverlayDefault(argMetadata); ok {
			resolverDefaults = append(resolverDefaults, fn.newUserDefault(argMetadata, configValueToString(value)))
		} else if argMetadata.IsWorkspace() {
			// Workspace args inherit the workspace in scope only when the user
			// did not configure one explicitly. A settings value may itself be
			// a module reference, so it must go through the ordinary object
			// default resolver above instead of being shadowed by injection.
			workspaceArgs = append(workspaceArgs, argMetadata)
		} else if argMetadata.isContextual() {
			ctxArgs = append(ctxArgs, argMetadata)
		}
	}

	if err := fn.setEnvSettingArgs(ctx, envArgs, args, req); err != nil {
		return err
	}

	if len(ctxArgs) > 0 || len(userDefaults) > 0 || len(workspaceArgs) > 0 || len(resolverDefaults) > 0 {
		type argInput struct {
			argName string
			val     dagql.IDType
		}

		srv := dagql.CurrentDagqlServer(ctx)
		eg, ctx := errgroup.WithContext(ctx)

		// Process "contextual arguments", aka objects with a `defaultPath`
		ctxArgVals := make([]*argInput, len(ctxArgs))
		for i, arg := range ctxArgs {
			eg.Go(func() error {
				ctxVal, err := fn.loadContextualArg(ctx, srv, arg)
				if err != nil {
					return fmt.Errorf("load contextual arg %q: %w", arg.Name, err)
				}
				if ctxVal == nil {
					// The contextual value is unavailable and the arg is
					// optional: leave it unset.
					return nil
				}

				ctxArgVals[i] = &argInput{
					argName: arg.Name,
					val:     ctxVal,
				}

				return nil
			})
		}

		// Process workspace arguments - automatically inject workspace when not set
		workspaceArgVals := make([]*argInput, len(workspaceArgs))
		for i, arg := range workspaceArgs {
			eg.Go(func() error {
				wsVal, err := fn.loadWorkspaceArg(ctx, srv)
				if err != nil {
					return fmt.Errorf("load workspace arg %q: %w", arg.Name, err)
				}

				workspaceArgVals[i] = &argInput{
					argName: arg.Name,
					val:     wsVal,
				}

				return nil
			})
		}

		// Process user-defined user defaults for objects (and lists of objects)
		type userDefaultArgInput struct {
			argName string
			val     dagql.Input
		}
		userDefaultVals := make([]*userDefaultArgInput, len(userDefaults))
		for i, userDefault := range userDefaults {
			eg.Go(func() error {
				input, err := userDefault.DagqlID(ctx)
				if err != nil {
					return err
				}
				arg := userDefault.Arg
				userDefaultVals[i] = &userDefaultArgInput{
					argName: arg.Name,
					val:     input,
				}
				return nil
			})
		}

		resolverInputs := make([]dagql.Input, len(resolverDefaults))
		resolverDigests := make([][]string, len(resolverDefaults))
		for i, resolverDefault := range resolverDefaults {
			eg.Go(func() error {
				input, err := resolverDefault.DagqlID(ctx)
				if err != nil {
					return err
				}
				digests, err := objectInputDigests(ctx, srv, input)
				if err != nil {
					return fmt.Errorf("%s: %w", resolverDefault, err)
				}
				resolverInputs[i] = input
				resolverDigests[i] = append([]string{resolverDefault.Arg.Name}, digests...)
				return nil
			})
		}

		if err := eg.Wait(); err != nil {
			return err
		}

		if len(resolverDigests) > 0 {
			parts := []string{schemaOverlayInput}
			for _, digests := range resolverDigests {
				parts = append(parts, digests...)
			}
			if err := req.SetImplicitInput(ctx, schemaOverlayInput, dagql.NewString(hashutil.HashStrings(parts...).String())); err != nil {
				return err
			}
			req.ResolverInputs = make(map[string]dagql.Input, len(resolverInputs))
			for i, resolverDefault := range resolverDefaults {
				req.ResolverInputs[resolverDefault.Arg.Name] = dagql.Opt(resolverInputs[i])
			}
		}

		for _, arg := range ctxArgVals {
			if arg == nil {
				continue
			}
			args[arg.argName] = dagql.Opt(arg.val)
			if err := req.SetArgInput(ctx, arg.argName, dagql.Opt(arg.val), false); err != nil {
				return err
			}
		}
		for _, arg := range workspaceArgVals {
			if arg == nil {
				continue
			}
			args[arg.argName] = dagql.Opt(arg.val)
			if err := req.SetArgInput(ctx, arg.argName, dagql.Opt(arg.val), false); err != nil {
				return err
			}
		}
		for _, arg := range userDefaultVals {
			if arg != nil {
				args[arg.argName] = dagql.Opt(arg.val)
				if err := req.SetArgInput(ctx, arg.argName, dagql.Opt(arg.val), false); err != nil {
					return err
				}
			}
		}
	}

	if mod := fn.mod.Self(); (len(mod.SchemaOverlay) > 0 || len(mod.ClientSettingNames) > 0) && mod.GetSource() != nil && mod.GetSource().SelfCallsEnabled() {
		if err := keyCallOnMainClient(ctx, req); err != nil {
			return err
		}
	}
	clientsDigest, err := fn.declaredClientsDigest(ctx, req)
	if err != nil {
		return err
	}
	if clientsDigest != "" {
		if err := req.SetImplicitInput(ctx, declaredClientsInput, dagql.NewString(clientsDigest)); err != nil {
			return err
		}
	}
	gitClientsDigest, err := fn.declaredGitClientsDigest(ctx)
	if err != nil || gitClientsDigest == "" {
		return err
	}
	// A result that used credentials the session lent to a declared client
	// requires them instead, as the call returns (see Call).
	return req.SetImplicitInput(ctx, declaredGitClientsInput, dagql.NewString(gitClientsDigest))
}

// envSetting returns NAME when arg is a constructor arg whose workspace
// setting is env://NAME.
func (fn *ModuleFunction) envSetting(arg *FunctionArg) (string, bool) {
	if fn.metadata.Name != "" || fn.mod.Self().WorkspaceConfig == nil {
		return "", false
	}
	_, val, _ := lookupConfigCaseInsensitive(fn.mod.Self().WorkspaceConfig, arg.OriginalName, arg.Name)
	return envSettingName(arg, val)
}

// setEnvSettingArgs sets each env:// setting from the main client's
// environment. An unset variable leaves the arg to the
// module's default, as if there were no setting.
func (fn *ModuleFunction) setEnvSettingArgs(ctx context.Context, envArgs []*FunctionArg, args map[string]dagql.Input, req *dagql.CallRequest) error {
	if len(envArgs) == 0 {
		return nil
	}
	query, err := CurrentQuery(ctx)
	if err != nil {
		return fmt.Errorf("get current query: %w", err)
	}
	mainClient, err := query.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return fmt.Errorf("access main client: %w", err)
	}
	mainCtx := engine.ContextWithClientMetadata(ctx, mainClient)
	for _, arg := range envArgs {
		name, _ := fn.envSetting(arg)
		value, ok, err := Host{}.LookupEnv(mainCtx, name)
		if err != nil {
			return fmt.Errorf("setting %q: read env://%s: %w", arg.Name, name, err)
		}
		if !ok {
			if slices.Contains(fn.mod.Self().RequiredEnvSettings, arg.Name) {
				return fmt.Errorf("missing required argument: %q (env://%s is not set)", arg.Name, name)
			}
			continue
		}
		callInput, err := fn.newUserDefault(arg, value).CallInput(ctx)
		var input dagql.Input
		if err == nil {
			input, err = decodeArgJSON(arg, callInput.Value)
		}
		if err != nil {
			return fmt.Errorf("setting %q: env://%s is not a valid %s: %w", arg.Name, name, arg.TypeDef.Self().ToType(), err)
		}
		args[arg.Name] = input
		if err := req.SetArgInput(ctx, arg.Name, input, false); err != nil {
			return err
		}
	}
	return nil
}

// declaresGitClients reports whether call, a module function's, is keyed on
// git clients its module declares (see DynamicInputsForCall).
func declaresGitClients(call *dagql.ResultCall) bool {
	if call == nil {
		return false
	}
	for _, input := range call.ImplicitInputs {
		if input != nil && input.Name == declaredGitClientsInput {
			return true
		}
	}
	return false
}

// agentConcurrencyKey keeps a module function call made on an agent's behalf
// from sharing one in-flight execution with the same call made by another
// agent, or by no agent. The calling agent decides what the call may do: a
// host-less module reading its owner's secret asks the owner for that agent
// and module (see Server.AuthorizeSecret), and another caller joining the
// execution while the owner decides would get the approved result, or the
// denial, without being asked about. Only joins are kept apart: the agent is
// not part of the call's cache key, so recipes and cached results are
// unchanged (see declineOwnerSecretReuse for those).
func agentConcurrencyKey(ctx context.Context, req *dagql.CallRequest) {
	if req == nil || req.ConcurrencyKey == "" {
		return
	}
	if agent, ok := CallerAgent(ctx); ok && agent.Self().Handle != "" {
		req.ConcurrencyKey += "\x00agent:" + agent.Self().Handle
	}
}

// declaredGitClientsDigest digests the git clients that the config governing
// the function's module declares, which its code may serve with the session's
// git credentials. It is empty when there are none.
func (fn *ModuleFunction) declaredGitClientsDigest(ctx context.Context) (string, error) {
	mod := fn.mod.Self()
	if !mod.Source.Valid || mod.Source.Value.Self() == nil {
		return "", nil
	}
	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return "", err
	}
	declared, err := ModuleDeclaredGitClients(ctx, dag, mod.Source.Value.Self())
	if err != nil {
		// A declaration that cannot be read must not fail calls that never
		// serve a git client, nor let a result computed meanwhile be reused.
		return "unreadable:" + rand.Text(), nil //nolint:nilerr // deliberate: no failure and no reuse
	}
	if len(declared) == 0 {
		return "", nil
	}
	keys := make([]string, 0, len(declared))
	for _, ref := range declared {
		keys = append(keys, workspace.GitClientKey(ref))
	}
	slices.Sort(keys)
	return hashutil.HashStrings(append([]string{declaredGitClientsInput}, slices.Compact(keys)...)...).String(), nil
}

// declaredClientsDigest digests the local clients declared for the function's
// module, and theirs in turn. It is empty when there are none.
//
// A module loaded as a directory through a workspace that is not the host's
// takes them from that workspace's selected config, read from the module's own
// tree, and its clients from that workspace. A local module's are the current
// workspace's. A module of a Git source is keyed on its commit instead.
func (fn *ModuleFunction) declaredClientsDigest(ctx context.Context, req *dagql.CallRequest) (string, error) {
	mod := fn.mod.Self()
	if !mod.Source.Valid || mod.Source.Value.Self() == nil {
		return "", nil
	}
	src := mod.Source.Value.Self()
	if wsRes := src.Workspace; src.Kind == ModuleSourceKindDir && wsRes.Self() != nil && wsRes.Self().HostPath() == "" {
		configPath := wsRes.Self().ConfigFile
		if configPath == "" {
			return "", nil
		}
		dag, err := CurrentDagqlServer(ctx)
		if err != nil {
			return "", err
		}
		declared, err := moduleTreeLocalClients(ctx, dag, src, configPath)
		if err != nil {
			// As for the git clients: declarations that cannot be read must
			// not fail the call, nor let a result computed meanwhile be reused.
			return "unreadable:" + rand.Text(), nil //nolint:nilerr // deliberate: no failure and no reuse
		}
		targets := clientClosure(src.SourceRootSubpath, func(modulePath string) []string { return declared[modulePath] })
		if len(targets) == 0 {
			return "", nil
		}
		return clientsDigest(ctx, dag, wsRes, targets, false, req)
	}
	if src.Kind != ModuleSourceKindLocal || src.Local == nil {
		return "", nil
	}

	var ws *Workspace
	if bound, ok := WorkspaceFromContext(ctx); ok {
		ws = bound.Self()
	} else {
		query, err := CurrentQuery(ctx)
		if err != nil {
			return "", err
		}
		ws, err = query.Server.CurrentWorkspace(ctx)
		if errors.Is(err, ErrNoCurrentWorkspace) {
			return "", nil
		}
		if err != nil {
			return "", err
		}
	}
	if ws.HostPath() == "" {
		return "", nil
	}
	modulePath, err := filepath.Rel(ws.HostPath(), filepath.Join(src.Local.ContextDirectoryPath, src.SourceRootSubpath))
	if err != nil {
		return "", err
	}

	targets := clientClosure(filepath.ToSlash(modulePath), ws.ModuleClients)
	if len(targets) == 0 {
		return "", nil
	}

	dag, err := CurrentDagqlServer(ctx)
	if err != nil {
		return "", err
	}
	var wsRes dagql.ObjectResult[*Workspace]
	if err := dag.Select(ctx, dag.Root(), &wsRes, dagql.Selector{Field: "currentWorkspace"}); err != nil {
		return "", err
	}
	// A source that the gate serves no defaults (see workspaceLocalPath) must
	// not share the results of one with the same code that it serves them.
	served := src.Local.ClientID != "" && src.Local.ClientID == ws.ClientID
	return clientsDigest(ctx, dag, wsRes, targets, served, req)
}

// clientClosure returns, in order, the clients declared for the module at
// modulePath and, in turn, theirs.
func clientClosure(modulePath string, declared func(modulePath string) []string) []string {
	targets := map[string]bool{}
	pending := slices.Clone(declared(modulePath))
	for len(pending) > 0 {
		target := pending[0]
		pending = pending[1:]
		if targets[target] {
			continue
		}
		targets[target] = true
		pending = append(pending, declared(target)...)
	}
	return slices.Sorted(maps.Keys(targets))
}

// clientsDigest digests the modules at targets in the workspace and, if
// served, the schema overlay and settings the workspace serves them with.
// When one of those may name an object, which can change while the workspace
// does not, the call is also keyed on the main client.
func clientsDigest(ctx context.Context, dag *dagql.Server, ws dagql.ObjectResult[*Workspace], targets []string, served bool, req *dagql.CallRequest) (string, error) {
	inputs := []string{declaredClientsInput}
	for _, target := range targets {
		local, _ := ws.Self().ModuleDefaults(target)
		if !served || len(local.SchemaOverlay) == 0 && len(local.Settings) == 0 {
			continue
		}
		encoded, err := json.Marshal(local)
		if err != nil {
			return "", err
		}
		inputs = append(inputs, target, string(encoded))
		if mayNameObject(local) {
			if err := keyCallOnMainClient(ctx, req); err != nil {
				return "", err
			}
		}
	}
	for _, target := range targets {
		var targetDigest string
		if err := dag.Select(ctx, ws, &targetDigest,
			dagql.Selector{
				Field: "moduleSource",
				Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String("/" + target)}},
			},
			dagql.Selector{Field: "digest"},
		); err != nil {
			// A target that does not resolve must not fail calls that never
			// serve it. Its error stands in for its digest: a call that serves
			// it fails uncached, and one that keeps the error sees it change.
			targetDigest = "unresolved:" + StripErrorOrigins(err.Error())
		}
		inputs = append(inputs, target, targetDigest)
	}
	return hashutil.HashStrings(inputs...).String(), nil
}

func mayNameObject(local workspace.ModuleDefaults) bool {
	values := slices.Collect(maps.Values(local.Settings))
	for _, entry := range local.SchemaOverlay {
		values = append(values, entry.DefaultValue)
	}
	return slices.ContainsFunc(values, func(value any) bool {
		switch value := value.(type) {
		case string:
			return true
		case []any:
			return slices.ContainsFunc(value, func(elem any) bool {
				_, ok := elem.(string)
				return ok
			})
		}
		return false
	})
}

func keyCallOnMainClient(ctx context.Context, req *dagql.CallRequest) error {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return err
	}
	client, err := query.NonModuleParentClientMetadata(ctx)
	if err != nil {
		return err
	}
	return req.SetImplicitInput(ctx, mainClientInput, dagql.NewString(client.SessionID+"/"+client.ClientID))
}

// objectInputDigests returns the content-preferred digest of each object
// that input, an ID or a list of IDs, names.
func objectInputDigests(ctx context.Context, srv *dagql.Server, input dagql.Input) ([]string, error) {
	inputs := []dagql.Input{input}
	if list, ok := input.(dagql.DynamicArrayInput); ok {
		inputs = list.Values
	}
	digests := make([]string, 0, len(inputs))
	for _, input := range inputs {
		idable, ok := dagql.UnwrapAs[dagql.IDable](input)
		if !ok {
			return nil, fmt.Errorf("not an object: %T", input)
		}
		id, err := idable.ID()
		if err != nil {
			return nil, err
		}
		res, err := srv.Load(ctx, id)
		if err != nil {
			return nil, err
		}
		frame, err := res.ResultCall()
		if err != nil {
			return nil, err
		}
		dgst, err := frame.ContentPreferredDigest(ctx)
		if err != nil {
			return nil, err
		}
		digests = append(digests, dgst.String())
	}
	return digests, nil
}

// runtimeLessSDK is implemented by SDKs that call a module without loading a
// runtime, such as a module entrypoint evaluated in the engine.
type runtimeLessSDK interface {
	HasNoRuntime() bool
}

func (fn *ModuleFunction) loadFunctionRuntime(ctx context.Context) (_ ModuleRuntime, rerr error) {
	mod := fn.mod.Self()
	var noRuntime bool
	if !mod.Runtime.Valid && mod.Source.Valid {
		sdk, ok := mod.Source.Value.Self().SDKImpl.(runtimeLessSDK)
		noRuntime = ok && sdk.HasNoRuntime()
	}
	if !noRuntime {
		// hide all this internal plumbing making up the call
		var hideSpan trace.Span
		ctx, hideSpan = Tracer(ctx).Start(ctx, "load sdk runtime", telemetry.Internal())
		defer telemetry.EndWithCause(hideSpan, &rerr)
	}

	if mod.Runtime.Valid {
		return &ContainerRuntime{Container: mod.Runtime.Value}, nil
	}

	if !mod.Source.Valid {
		return nil, fmt.Errorf("no source")
	}

	runtimeImpl, ok := mod.Source.Value.Self().SDKImpl.AsRuntime()
	if !ok {
		return nil, fmt.Errorf("no runtime implemented")
	}

	runtime, err := runtimeImpl.Runtime(ctx, mod.SDKDeps(), mod.Source.Value)
	if err != nil {
		return nil, fmt.Errorf("failed to load runtime: %w", err)
	}

	return runtime, nil
}

func (fn *ModuleFunction) Call(ctx context.Context, opts *CallOpts) (t dagql.AnyResult, rerr error) {
	mod := fn.mod.Self()

	lg := bklog.G(ctx).WithField("module", mod.Name()).WithField("function", fn.metadata.Name)
	if fn.objDef != nil {
		lg = lg.WithField("object", fn.objDef.Name)
	}
	ctx = bklog.WithLogger(ctx, lg)

	// Capture analytics for the function call.
	// Calls without function name are internal and excluded.
	fn.recordCall(ctx)

	curCall := dagql.CurrentCall(ctx)
	execMD := engineutil.ExecutionMetadata{
		Internal: true,
	}
	if curCall != nil {
		callDigest, err := curCall.RecipeDigest(ctx)
		if err != nil {
			return nil, fmt.Errorf("compute function exec call digest: %w", err)
		}
		execMD.CallDigest = callDigest
		// The runtime execution runs the user's function: give it the
		// function call's identity, not the runtime container's.
		SetExecutionIdentity(ctx, &execMD)
	}

	callInputs, err := fn.setCallInputs(ctx, opts)
	if err != nil {
		return nil, fmt.Errorf("set call inputs: %w", err)
	}

	bklog.G(ctx).Debug("function call")
	defer func() {
		bklog.G(ctx).Debug("function call done")
		if rerr != nil && !isSocketServerStop(ctx, rerr) {
			bklog.G(ctx).WithError(rerr).Error("function call errored")
		}
	}()

	parentJSON, err := moduleFunctionReceiver(ctx, fn.mod, fn.objDef, opts)
	if err != nil {
		return nil, err
	}

	fnCall := newFunctionCall(FunctionCall{
		Name:      fn.metadata.OriginalName,
		Parent:    parentJSON,
		InputArgs: callInputs,
	})
	fnCall.ResultScope = dagql.CurrentResultScope(ctx)
	fnCall.declineReuseWhenPrompted(ctx)
	defer func() { declineReuseOfFailedCall(ctx, fnCall, rerr) }()
	fnCall.composingAgentHandle = composingAgentHandle(ctx)
	fnCall.inheritedAgentHandle = inheritedAgentHandle(ctx)
	if fn.objDef != nil {
		fnCall.ParentName = fn.objDef.OriginalName
	}
	fnCall.cacheTTLSeconds = fn.explicitCacheTTLSeconds()
	if declaresGitClients(curCall) {
		fnCall.trackBorrowing()
	}
	// Carry the receiver object (with its dagql ID) engine-side so the module can
	// reach it via Query.currentNode. It rides the fnCall by reference into the
	// nested client session (ServeHTTPToNestedClient) for both in-process and
	// containerized runtimes. Nil for top-level / constructor calls.
	if obj, ok := opts.ParentTyped.(dagql.AnyObjectResult); ok {
		fnCall.parentTyped = obj
	}
	// Stamp the agent whose turn dispatched this call, so the function's own
	// nested API calls can resolve it (core.CallerAgent): message provenance
	// and the waits-for deadlock guard read it at the engine's central
	// enqueue/await paths. CallerAgent rather than AgentFromContext, so a
	// module function calling another module function propagates the agent
	// through arbitrary nesting.
	if caller, ok := CallerAgent(ctx); ok {
		fnCall.SetCallerAgent(caller)
	}
	// The function's own call, which the cache installed as the caller of
	// what runs under it, is the caller of the calls its module makes.
	fnCall.callerRecipe = dagql.CallerRecipe(ctx)
	// The part reads they make count as reads made under the function's
	// call, which the recipe alone doesn't say: a session-bound call's own
	// reads count, under the call above it.
	fnCall.readScope = dagql.CurrentReadScope(ctx)
	// A call made as the engine's own work, such as an SDK building a
	// module's runtime, carries that to everything its module does to answer
	// it: its calls are internal in telemetry, as the engine's own selects
	// are, down through any module it calls in turn.
	fnCall.engineWork = IsEngineWork(ctx)

	// hide all this internal plumbing making up the call
	hideCtx := dagql.WithSkip(ctx)

	runtime, err := fn.loadFunctionRuntime(hideCtx)
	if err != nil {
		return nil, fmt.Errorf("failed to load runtime: %w", err)
	}

	// Delegate the actual function execution to the runtime
	err = runtime.Call(ctx, &execMD, fnCall, fn.mod)
	// What the function's work borrowed of the session's resources, which
	// its key doesn't name, its result requires.
	if borrowErr := dagql.RequireSessionResourcesOf(ctx, fnCall.borrowedResults()...); borrowErr != nil {
		return nil, borrowErr
	}
	returned, returnedSet, returnStateErr := fnCall.returnResult()
	if returnStateErr != nil {
		return nil, returnStateErr
	}
	if err != nil {
		if returnedSet && returned.HasError {
			return nil, functionCallReturnError(ctx, returned, err)
		}
		return nil, err
	}

	if !returnedSet {
		if fnCall.Name == "" {
			return nil, fmt.Errorf("constructor completed without returning a value")
		}
		return nil, fmt.Errorf("function %q completed without returning a value", fnCall.Name)
	}
	if returned.HasError {
		return nil, functionCallReturnError(ctx, returned, nil)
	}

	returnValue, err := fn.returnType.ConvertFromSDKResult(ctx, returned.Value)
	if err != nil {
		return nil, fmt.Errorf("convert return value: %w", err)
	}

	if returnValue != nil && fn.hasWorkspaceArgs() {
		returnType := fn.returnType
		for nullable, ok := returnType.(*NullableType); ok; nullable, ok = returnType.(*NullableType) {
			returnType = nullable.Inner
		}
		if _, ok := returnType.(*ModuleObjectType); ok {
			returnedContent := NewCollectedContent()
			if err := fn.returnType.CollectContent(ctx, returnValue, returnedContent); err != nil {
				return nil, fmt.Errorf("collect content: %w", err)
			}

			// If this function accepts Workspace args and returns a user module
			// object, set a content digest on the result derived from all content
			// it returned. This ensures downstream calls that reference this
			// result get a different cache key when the underlying content
			// changes.
			returnValue, err = returnValue.WithContentDigestAny(ctx, returnedContent.Digest())
			if err != nil {
				return nil, fmt.Errorf("set content digest on module function return value: %w", err)
			}
		}
	}

	declineOwnerSecretReuse(ctx, fnCall, returnValue)
	return returnValue, nil
}

// functionCallReturnError is the error a function call fails with when its
// function returned an Error (FunctionCall.ReturnError), as a value or by
// ID: that Error, with its origin (see functionCallErrorWithOrigin). runErr
// is the failure of the call's runtime, if it failed too.
func functionCallReturnError(ctx context.Context, returned functionCallReturn, runErr error) error {
	if returned.Error != nil {
		dagErr, err := functionCallErrorWithOrigin(ctx, returned.Error.Clone(), runErr)
		if err != nil {
			return err
		}
		return dagErr
	}
	dagErr, err := functionCallReturnedError(ctx, returned.ErrorID, runErr)
	if err != nil {
		return err
	}
	return dagErr
}

// moduleFunctionReceiver is the receiver a function of mod is called with: its
// fields as JSON or, for an SDK that reads objects in the engine, its ID.
func moduleFunctionReceiver(ctx context.Context, mod dagql.ObjectResult[*Module], def *ObjectTypeDef, opts *CallOpts) ([]byte, error) {
	if def != nil && mod.Self().receivesObjectIDs() {
		if _, ok := dagql.UnwrapAs[*ModuleObject](opts.ParentTyped); ok {
			id, named, err := ownModuleObjectID(ctx, mod, def, opts.ParentTyped)
			if err != nil {
				return nil, fmt.Errorf("convert receiver: %w", err)
			}
			if named {
				return json.Marshal(id)
			}
		}
	}
	return moduleFunctionReceiverJSON(ctx, opts)
}

// declineOwnerSecretReuse keeps result, returned by the function call fnCall,
// from being reused when the call read a secret through its owner's host for
// one agent (see FunctionCall.MarkOwnerSecretRead): the result may be derived
// from that secret, while the call's cache key only names its arguments, so
// another session, agent or caller could otherwise get it without asking.
// It must be called with the resolver's own context.
//
// Such a call declines reuse (dagql.DeclineReuse): no other call is answered
// with its result, and the calls made on the result are its own too. A call
// that asked the user did so when it first asked (FunctionCall.MarkPrompted),
// and does so here again, which changes nothing.
//
// A result the cache already holds (dagql.CacheBacked), such as a Container
// the function built or loaded, is the very entry every other call reaching it
// shares. A call that asked the user declines reuse with it as well: the
// entry stays as it is for the others, and the call isn't taught to it. A
// call that only read its owner's secret and returns such a result declines
// persistence alone, as its result carries the secret as a session resource it
// requires, so another session cannot reuse it without holding the secret
// itself.
func declineOwnerSecretReuse(ctx context.Context, fnCall *FunctionCall, result dagql.AnyResult) {
	if fnCall.Prompted() {
		// Whatever it returns may encode the user's answer: never reuse
		// it, even if it is a result the cache holds for others (see
		// FunctionCall.MarkPrompted).
		dagql.DeclineReuse(ctx)
		return
	}
	if !fnCall.OwnerSecretRead() {
		return
	}
	dagql.DeclinePersistence(ctx)
	if !dagql.CacheBacked(result) {
		dagql.DeclineReuse(ctx)
	}
}

// declineReuseOfFailedCall has a call that failed decline reuse as one that
// succeeded would (declineOwnerSecretReuse), when it asked the user or read a
// secret through its owner's host first: the error may say what it read, and
// the caller that catches it, or the calls waiting on this one, must know that
// the call stands alone.
func declineReuseOfFailedCall(ctx context.Context, fnCall *FunctionCall, err error) {
	if err != nil {
		declineOwnerSecretReuse(ctx, fnCall, nil)
	}
}

// A receiver's SDK form depends on the receiver result and the active result
// scope, not on the function called. Each call on a collection item receives
// the whole collection, so a session keeps its recent conversions of attached
// receivers by result and scope (see convertedReceivers); concurrent calls
// wait for the first conversion.
func moduleFunctionReceiverJSON(ctx context.Context, opts *CallOpts) ([]byte, error) {
	convert := func(ctx context.Context) ([]byte, error) {
		parentFields, err := moduleFunctionReceiverFields(ctx, opts)
		if err != nil {
			return nil, fmt.Errorf("convert receiver: %w", err)
		}
		parentJSON, err := json.Marshal(parentFields)
		if err != nil {
			return nil, fmt.Errorf("marshal parent value: %w", err)
		}
		return parentJSON, nil
	}
	if _, ok := dagql.UnwrapAs[*ModuleObject](opts.ParentTyped); !ok {
		return convert(ctx)
	}
	// Scopes other than artifact views have no identity to key the result by.
	var scopeKey string
	switch scope := dagql.CurrentResultScope(ctx).(type) {
	case nil:
	case *ArtifactView:
		scopeKey = scope.key
	default:
		return convert(ctx)
	}
	id, err := opts.ParentTyped.ID()
	if err != nil || id == nil || id.EngineResultID() == 0 {
		return convert(ctx)
	}
	cache, err := dagql.EngineCache(ctx)
	if err != nil {
		return nil, err
	}
	metadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, err
	}
	// The conversion attaches the receiver's inline objects to this session,
	// so its handles are valid only here. Arbitrary values are found by key
	// alone, so the key carries the session.
	key := fmt.Sprintf("module-receiver-sdk-input:%q", metadata.SessionID)
	res, err := cache.GetOrInitArbitrary(ctx, metadata.SessionID, key, func(context.Context) (any, error) {
		return newConvertedReceivers(maxConvertedReceiversWeight), nil
	})
	if err != nil {
		return nil, err
	}
	receivers, ok := res.Value().(*convertedReceivers)
	if !ok {
		return nil, fmt.Errorf("invalid converted receivers %T", res.Value())
	}
	return receivers.get(ctx, convertedReceiverKey{resultID: id.EngineResultID(), scope: scopeKey}, convert)
}

// Serialize receivers through the same scoped conversion as object arguments.
// Serializing Fields directly would leave nested inline collections unfiltered.
func moduleFunctionReceiverFields(ctx context.Context, opts *CallOpts) (map[string]any, error) {
	receiver, ok := dagql.UnwrapAs[*ModuleObject](opts.ParentTyped)
	if !ok {
		return opts.ParentFields, nil
	}
	typ := &ModuleObjectType{mod: receiver.Module, typeDef: receiver.TypeDef}
	value, err := typ.ConvertToSDKInput(ctx, opts.ParentTyped)
	if err != nil {
		return nil, err
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("expected receiver object fields, got %T", value)
	}
	return fields, nil
}

// hasWorkspaceArgs returns true if any of the function's arguments are of type Workspace.
func (fn *ModuleFunction) hasWorkspaceArgs() bool {
	for _, argRes := range fn.metadata.Args {
		if argRes.Self().IsWorkspace() {
			return true
		}
	}
	return false
}

func (fn *ModuleFunction) ReturnType() (ModType, error) {
	return fn.returnType, nil
}

func (fn *ModuleFunction) ArgType(argName string) (ModType, error) {
	arg, ok := fn.lookupArg(argName)
	if !ok {
		return nil, fmt.Errorf("find arg %q", argName)
	}
	return arg.modType, nil
}

// lookupArg finds an argument by its schema name, or by a name that
// normalizes to it with the module's naming rules.
func (fn *ModuleFunction) lookupArg(name string) (*UserModFunctionArg, bool) {
	if arg, ok := fn.args[name]; ok {
		return arg, true
	}
	arg, ok := fn.args[fn.mod.Self().Namer().ArgName(name)]
	return arg, ok
}

func moduleAnalyticsProps(mod *Module, prefix string, props map[string]string) {
	props[prefix+"module_name"] = mod.Name()

	source := mod.Source.Value.Self()
	switch source.Kind {
	case ModuleSourceKindLocal:
		props[prefix+"source_kind"] = "local"
		props[prefix+"local_subpath"] = source.SourceRootSubpath
	case ModuleSourceKindGit:
		git := source.Git
		props[prefix+"source_kind"] = "git"
		props[prefix+"git_symbolic"] = git.Symbolic
		props[prefix+"git_clone_url"] = git.CloneRef // todo(guillaume): remove as deprecated
		props[prefix+"git_clone_ref"] = git.CloneRef
		props[prefix+"git_subpath"] = source.SourceRootSubpath
		props[prefix+"git_version"] = git.Version
		props[prefix+"git_commit"] = git.Commit
		props[prefix+"git_html_repo_url"] = git.HTMLRepoURL
	}
}

// loadContainerFromAddress loads a Container from a given address using the Address API.
func loadContainerFromAddress(ctx context.Context, dag *dagql.Server, address string) (dagql.IDType, error) {
	addr, err := resolveUserAddress(ctx, dag, address)
	if err != nil {
		return nil, fmt.Errorf("load address %q for container default: %w", address, err)
	}

	var ctr dagql.ObjectResult[*Container]
	err = dag.Select(ctx, addr, &ctr,
		dagql.Selector{Field: "container"},
	)
	if err != nil {
		return nil, fmt.Errorf("load container from address %q: %w", address, err)
	}

	ctrID, err := ctr.ID()
	if err != nil {
		return nil, fmt.Errorf("get contextual container ID: %w", err)
	}
	return dagql.NewID[*Container](ctrID), nil
}

// loadContextualArg loads a contextual argument from the module context directory or address.
//
// For Directory, it will load the directory from the module context directory.
// For File, it will load the directory containing the file and then query the file ID from this directory.
// For Container, it will load from the given address (e.g. "alpine:latest").
//
// This functions returns the ID of the loaded object.
func (fn *ModuleFunction) loadContextualArg(
	ctx context.Context,
	dag *dagql.Server,
	arg *FunctionArg,
) (dagql.IDType, error) {
	if arg.TypeDef.Self().Kind != TypeDefKindObject {
		return nil, fmt.Errorf("contextual argument %q must be an object", arg.OriginalName)
	}
	if dag == nil {
		return nil, fmt.Errorf("dagql server is nil but required for contextual argument %q", arg.OriginalName)
	}

	// Handle Container types with DefaultAddress
	if arg.DefaultAddress != "" {
		if arg.TypeDef.Self().AsObject.Value.Self().Name != "Container" {
			return nil, fmt.Errorf("defaultAddress can only be used with Container type, not %s", arg.TypeDef.Self().AsObject.Value.Self().Name)
		}
		return loadContainerFromAddress(ctx, dag, arg.DefaultAddress)
	}

	if arg.DefaultPath == "" {
		return nil, fmt.Errorf("argument %q is not a contextual argument", arg.OriginalName)
	}

	switch arg.TypeDef.Self().AsObject.Value.Self().Name {
	case "Directory":
		dir, err := fn.mod.Self().ContextSource.Value.Self().LoadContextDir(ctx, dag, arg.DefaultPath, CopyFilter{
			Exclude: arg.Ignore,
		})
		if err != nil {
			return nil, fmt.Errorf("load contextual directory %q: %w", arg.DefaultPath, err)
		}
		dirID, err := dir.ID()
		if err != nil {
			return nil, fmt.Errorf("get contextual directory ID %q: %w", arg.DefaultPath, err)
		}
		return dagql.NewID[*Directory](dirID), nil

	case "File":
		f, err := fn.mod.Self().ContextSource.Value.Self().LoadContextFile(ctx, dag, arg.DefaultPath)
		if err != nil {
			return nil, fmt.Errorf("load contextual file %q: %w", arg.DefaultPath, err)
		}
		fileID, err := f.ID()
		if err != nil {
			return nil, fmt.Errorf("get contextual file ID %q: %w", arg.DefaultPath, err)
		}
		return dagql.NewID[*File](fileID), nil

	case "GitRepository", "GitRef":
		id, err := fn.loadContextualGitArg(ctx, dag, arg)
		if err != nil && arg.TypeDef.Self().Optional && errors.Is(err, ErrNoGitContext) {
			// The context simply isn't a git checkout (`dagger init` before
			// `git init`, an exported source tree). That's a legitimate
			// environment, not an error, so resolve a nullable arg to null
			// and let the function proceed without git info. SDK codegen
			// marks every defaultPath arg optional in the schema, so in
			// practice this covers all contextual git args; modules decide
			// how strictly to treat a null. A .git that exists but is
			// unusable -- a dead submodule/worktree pointer, a corrupt repo
			// -- is a broken environment and fails the call instead (see
			// ModuleSource.LoadContextGit / MaterializeHostGitCheckout).
			slog.Warn("skipping contextual git argument: module context has no git checkout",
				"function", fn.metadata.Name,
				"arg", arg.OriginalName,
				"defaultPath", arg.DefaultPath)
			return nil, nil
		}
		return id, err
	}

	return nil, fmt.Errorf("unknown contextual argument type %q", arg.TypeDef.Self().AsObject.Value.Self().Name)
}

// loadContextualGitArg resolves a +defaultPath argument for GitRepository or
// GitRef types. For local modules with a local git path (. or .git), it uses
// a cache-keyed selector to prevent errant reloads. Otherwise it loads from
// the module context or parses a remote git URL.
func (fn *ModuleFunction) loadContextualGitArg(
	ctx context.Context,
	dag *dagql.Server,
	arg *FunctionArg,
) (dagql.IDType, error) {
	isLocalMod := fn.mod.Self().ContextSource.Value.Self().Kind == ModuleSourceKindLocal
	cleanedPath := filepath.Clean(strings.Trim(arg.DefaultPath, "/"))
	isLocalGit := cleanedPath == "." || cleanedPath == ".git"

	if isLocalMod && isLocalGit {
		switch arg.TypeDef.Self().AsObject.Value.Self().Name {
		case "GitRepository":
			repo, err := fn.mod.Self().ContextSource.Value.Self().LoadContextGit(ctx, dag)
			if err != nil {
				return nil, fmt.Errorf("load contextual git repository %q: %w", arg.DefaultPath, err)
			}
			repoID, err := repo.ID()
			if err != nil {
				return nil, fmt.Errorf("get contextual git repository ID %q: %w", arg.DefaultPath, err)
			}
			return dagql.NewID[*GitRepository](repoID), nil

		case "GitRef":
			repo, err := fn.mod.Self().ContextSource.Value.Self().LoadContextGit(ctx, dag)
			if err != nil {
				return nil, fmt.Errorf("load contextual git ref %q: %w", arg.DefaultPath, err)
			}
			var gitRef dagql.ObjectResult[*GitRef]
			err = dag.Select(ctx, repo, &gitRef,
				dagql.Selector{Field: "head"},
			)
			if err != nil {
				return nil, fmt.Errorf("load contextual git ref %q: %w", arg.DefaultPath, err)
			}
			gitRefID, err := gitRef.ID()
			if err != nil {
				return nil, fmt.Errorf("get contextual git ref ID %q: %w", arg.DefaultPath, err)
			}
			return dagql.NewID[*GitRef](gitRefID), nil
		}
	}

	var git dagql.ObjectResult[*GitRepository]
	if isLocalGit {
		var err error
		git, err = fn.mod.Self().ContextSource.Value.Self().LoadContextGit(ctx, dag)
		if err != nil {
			return nil, err
		}
	} else if gitURL, err := gitutil.ParseURL(arg.DefaultPath); err == nil {
		args := []dagql.NamedInput{
			{Name: "url", Value: dagql.String(gitURL.String())},
		}
		if gitURL.Fragment != nil {
			args = append(args, dagql.NamedInput{Name: "ref", Value: dagql.String(gitURL.Fragment.Ref)})
		}
		err := dag.Select(ctx, dag.Root(), &git,
			dagql.Selector{Field: "git", Args: args},
		)
		if err != nil {
			return nil, fmt.Errorf("load contextual git repository: %w", err)
		}
	} else {
		return nil, fmt.Errorf("parse git URL %q: %w", arg.DefaultPath, err)
	}

	switch arg.TypeDef.Self().AsObject.Value.Self().Name {
	case "GitRepository":
		gitID, err := git.ID()
		if err != nil {
			return nil, fmt.Errorf("get contextual git repository ID: %w", err)
		}
		return dagql.NewID[*GitRepository](gitID), nil
	case "GitRef":
		var gitRef dagql.ObjectResult[*GitRef]
		err := dag.Select(ctx, git, &gitRef,
			dagql.Selector{Field: "head"},
		)
		if err != nil {
			return nil, fmt.Errorf("load contextual git ref: %w", err)
		}
		gitRefID, err := gitRef.ID()
		if err != nil {
			return nil, fmt.Errorf("get contextual git ref ID: %w", err)
		}
		return dagql.NewID[*GitRef](gitRefID), nil
	default:
		return nil, fmt.Errorf("unknown git contextual argument type %q", arg.TypeDef.Self().AsObject.Value.Self().Name)
	}
}

// callerInModuleFunction reports whether ctx is executing inside a module
// function body. It keys off an active function call, not merely a module in
// context: a direct client (CLI/SDK) and schema-walking flows like `dagger
// generate` load a module but run no function, and must still be allowed to
// auto-inject a Workspace. ErrNoCurrentModule and ErrNoCurrentFunctionCall are
// the direct-client signals and are swallowed; any other error is a real lookup
// failure.
func callerInModuleFunction(ctx context.Context) (bool, error) {
	query, err := CurrentQuery(ctx)
	if err != nil {
		return false, fmt.Errorf("get current query: %w", err)
	}
	_, err = query.CurrentFunctionCall(ctx)
	if errors.Is(err, ErrNoCurrentModule) || errors.Is(err, ErrNoCurrentFunctionCall) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("get current function call: %w", err)
	}
	return true, nil
}

// loadWorkspaceArg loads a workspace argument by resolving it through the
// currentWorkspace query. The workspace is automatically injected into
// module functions that declare a Workspace parameter when the ambient context
// has a current workspace.
func (fn *ModuleFunction) loadWorkspaceArg(
	ctx context.Context,
	dag *dagql.Server,
) (dagql.IDType, error) {
	if dag == nil {
		return nil, fmt.Errorf("dagql server is nil but required for workspace argument")
	}

	// Prefer a Workspace explicitly bound into the context (an LLM bound via
	// withWorkspace, or a generator/check group threading the workspace it was
	// rolled up from) over the ambient currentWorkspace, so every leaf in the
	// group resolves the same workspace under the same ID.
	//
	// This bound-workspace preference MUST be checked before the
	// callerInModuleFunction guard below: a generator/check leaf's
	// auto-injected Workspace! is resolved while running inside the module
	// runtime, so checking callerInModuleFunction first would reject the
	// seeded workspace and leave the leaf reading stale source. The workspace
	// is still explicit here — the group threaded it via WorkspaceToContext —
	// so this does not silently inherit a caller's workspace across modules.
	if boundWS, ok := WorkspaceFromContext(ctx); ok {
		wsID, err := boundWS.ID()
		if err != nil {
			return nil, fmt.Errorf("get bound workspace ID: %w", err)
		}
		return dagql.NewID[*Workspace](wsID), nil
	}

	// Otherwise a Workspace is auto-injected only for calls originating outside a
	// module function (a direct CLI/SDK client, or a schema-walking flow like
	// `dagger generate`). A running module function must pass a Workspace to its
	// dependencies explicitly, so a dependency does not silently inherit its
	// caller's workspace.
	if inModuleFunction, err := callerInModuleFunction(ctx); err != nil {
		return nil, err
	} else if inModuleFunction {
		return nil, fmt.Errorf("%w: workspace arguments are not inherited by module runtime calls; pass a Workspace explicitly", ErrNoCurrentWorkspace)
	}

	var ws dagql.ObjectResult[*Workspace]
	err := dag.Select(ctx, dag.Root(), &ws,
		dagql.Selector{
			Field: "currentWorkspace",
			Args: []dagql.NamedInput{
				{Name: "skipMigrationCheck", Value: dagql.Boolean(true)},
			},
		},
	)
	if err != nil {
		return nil, fmt.Errorf("load workspace: %w", err)
	}

	wsID, err := ws.ID()
	if err != nil {
		return nil, fmt.Errorf("get workspace ID: %w", err)
	}
	return dagql.NewID[*Workspace](wsID), nil
}

func (fn *ModuleFunction) applyIgnoreOnDir(ctx context.Context, dag *dagql.Server, arg *FunctionArg, value any) (any, error) {
	if kind := arg.TypeDef.Self().Kind; kind != TypeDefKindObject {
		return nil, fmt.Errorf("[kind=%v] argument %q must be of type Directory to apply ignore pattern: [%s]", kind, arg.OriginalName, strings.Join(arg.Ignore, ","))
	}
	if objName := arg.TypeDef.Self().AsObject.Value.Self().Name; objName != "Directory" {
		return nil, fmt.Errorf("[ObjName=%v] argument %q must be of type Directory to apply ignore pattern: [%s]", objName, arg.OriginalName, strings.Join(arg.Ignore, ","))
	}

	if dag == nil {
		return nil, fmt.Errorf("dagql server is nil but required to ignore pattern on directory %q", arg.OriginalName)
	}

	applyIgnore := func(dir dagql.IDable) (JSON, error) {
		var ignoredDir dagql.Result[*Directory]
		dirID, err := dir.ID()
		if err != nil {
			return nil, fmt.Errorf("get directory ID for ignore on %q: %w", arg.OriginalName, err)
		}

		err = dag.Select(ctx, dag.Root(), &ignoredDir,
			dagql.Selector{
				Field: "directory",
			},
			dagql.Selector{
				Field: "withDirectory",
				Args: []dagql.NamedInput{
					{Name: "path", Value: dagql.String("/")},
					{Name: "source", Value: dagql.NewID[*Directory](dirID)},
					{Name: "exclude", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(arg.Ignore...))},
				},
			},
		)
		if err != nil {
			return nil, fmt.Errorf("apply ignore pattern on directory %q: %w", arg.OriginalName, err)
		}

		ignoredDirID, err := ignoredDir.ID()
		if err != nil {
			return nil, fmt.Errorf("apply ignore pattern on directory %q: %w", arg.Name, err)
		}
		encodedDirID, err := ignoredDirID.Encode()
		if err != nil {
			return nil, fmt.Errorf("encode ignored directory ID for %q: %w", arg.Name, err)
		}

		return JSON(encodedDirID), nil
	}

	switch value := value.(type) {
	case dagql.AnyID:
		return applyIgnore(value)
	case dagql.ID[*Directory]:
		return applyIgnore(value)
	case dagql.Optional[dagql.IDType]:
		if !value.Valid {
			return nil, nil
		}
		id := value.Value
		if dirid, ok := id.(dagql.ID[*Directory]); ok {
			return applyIgnore(dirid)
		}
		return nil, fmt.Errorf("not a directory id: %#v", id)
	case dagql.DynamicOptional:
		if !value.Valid {
			return nil, nil
		}
		switch id := value.Value.(type) {
		case dagql.AnyID:
			return applyIgnore(id)
		case dagql.ID[*Directory]:
			return applyIgnore(id)
		case dagql.IDType:
			if dirid, ok := id.(dagql.ID[*Directory]); ok {
				return applyIgnore(dirid)
			}
			return nil, fmt.Errorf("not a directory id: %#v", id)
		default:
			return nil, fmt.Errorf("not a directory id: %#v", value.Value)
		}
	default:
		return nil, fmt.Errorf("argument %q must be of type Directory to apply ignore pattern ([%s]) but type is %#v", arg.OriginalName, strings.Join(arg.Ignore, ", "), value)
	}
}

// jsonListElements parses a JSON array default value into its elements. TOML
// array settings arrive JSON-encoded (see configValueToString); ok is false
// for plain strings, which callers split on commas instead.
func jsonListElements(userInput string) ([]any, bool) {
	trimmed := strings.TrimSpace(userInput)
	if !strings.HasPrefix(trimmed, "[") {
		return nil, false
	}
	var list []any
	if err := json.Unmarshal([]byte(trimmed), &list); err != nil {
		return nil, false
	}
	return list, true
}

// lookupConfigCaseInsensitive performs a case-insensitive lookup in a workspace
// config map, trying each of the provided names in order.
func lookupConfigCaseInsensitive(m map[string]any, names ...string) (string, any, bool) {
	for _, name := range names {
		for k, v := range m {
			if strings.EqualFold(k, name) {
				return k, v, true
			}
		}
	}
	return "", nil, false
}

// envSettingName returns NAME when val, the setting of arg, is env://NAME and
// arg is not an object. Object settings already read env:// as a secret.
func envSettingName(arg *FunctionArg, val any) (string, bool) {
	s, ok := val.(string)
	if !ok {
		return "", false
	}
	name, ok := strings.CutPrefix(s, "env://")
	if !ok || name == "" {
		return "", false
	}
	if arg.TypeDef.Self().Kind == TypeDefKindObject || isObjectListTypeDef(arg.TypeDef.Self()) {
		return "", false
	}
	return name, true
}

// decodeArgJSON decodes a JSON value as an input of arg's type.
func decodeArgJSON(arg *FunctionArg, value JSON) (dagql.Input, error) {
	var decoded any
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		return nil, err
	}
	return arg.TypeDef.Self().ToInput().Decoder().DecodeInput(decoded)
}

// configValueToString converts a typed config value to its string representation.
// Strings pass through as-is, bools become "true"/"false", numbers their decimal
// representation, and arrays are JSON-encoded.
func configValueToString(v any) string {
	switch val := v.(type) {
	case string:
		return val
	case bool:
		return strconv.FormatBool(val)
	case int64:
		return strconv.FormatInt(val, 10)
	case int:
		return strconv.Itoa(val)
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case []any:
		encoded, err := json.Marshal(val)
		if err != nil {
			return fmt.Sprint(val)
		}
		return string(encoded)
	case []string:
		encoded, err := json.Marshal(val)
		if err != nil {
			return fmt.Sprint(val)
		}
		return string(encoded)
	default:
		return fmt.Sprint(v)
	}
}
