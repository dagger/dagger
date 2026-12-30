package schema

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"time"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/sdk"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	dagqlintrospection "github.com/dagger/dagger/dagql/introspection"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	"github.com/opencontainers/go-digest"
	"github.com/vektah/gqlparser/v2/ast"
)

// introspectionDefaultToJSON converts a GraphQL default-value literal (as
// returned by GraphQL introspection) into a JSON-encoded value suitable for
// FunctionArg.DefaultValue. Most GraphQL literals (strings, numbers, booleans)
// are already valid JSON, but enum literals are bare identifiers (e.g. RED)
// and lists/objects can contain enums, so a typed dagql.Input — when
// available — is the only reliable way to re-encode them.
func introspectionDefaultToJSON(literal *string, argSpec dagql.InputSpec) (core.JSON, error) {
	if literal == nil {
		return nil, nil
	}
	if argSpec.Default != nil {
		encoded, err := json.Marshal(argSpec.Default)
		if err != nil {
			return nil, fmt.Errorf("marshal default %q: %w", *literal, err)
		}
		return core.JSON(encoded), nil
	}
	return core.JSON(*literal), nil
}

type moduleSchema struct{}

// typeDefNamingView is the view of the current typedef constructor call. It
// selects the rules the constructor normalizes the name with: a module's
// runtime calls with the engine version the module declares (see
// core.NamerFromContext). Public constructors that delegate to an internal
// one pass it on, so the internal call normalizes, and caches, the same way.
func typeDefNamingView(ctx context.Context) call.View {
	if cur := dagql.CurrentCall(ctx); cur != nil {
		return cur.View
	}
	return ""
}

var _ SchemaResolvers = &moduleSchema{}

// batchArgVersion is the first version with @batch arguments.
const batchArgVersion = "v1.0.2"

var moduleDirectives = []dagql.DirectiveSpec{
	{
		Name:        "collection",
		Description: dagql.FormatDescription("A dynamic collection with stored keys and an item lookup function."),
		Locations:   []dagql.DirectiveLocation{dagql.DirectiveLocationObject},
		ViewFilter:  AfterVersion("v1.0.0-0"),
	},
	{
		Name:        "keys",
		Description: dagql.FormatDescription("The stored keys field of a collection."),
		Locations:   []dagql.DirectiveLocation{dagql.DirectiveLocationFieldDefinition},
		ViewFilter:  AfterVersion("v1.0.0-0"),
	},
	{
		Name:        "get",
		Description: dagql.FormatDescription("The item lookup function of a collection."),
		Locations:   []dagql.DirectiveLocation{dagql.DirectiveLocationFieldDefinition},
		ViewFilter:  AfterVersion("v1.0.0-0"),
	},
	{
		Name:        "delta",
		Description: dagql.FormatDescription("Receives changes from the original collection."),
		Locations:   []dagql.DirectiveLocation{dagql.DirectiveLocationFieldDefinition},
		ViewFilter:  AfterVersion("v1.0.0-0"),
	},
	{
		Name:        "sourceMap",
		Description: dagql.FormatDescription(`Indicates the source information for where a given field is defined.`),
		Args: dagql.NewInputSpecs(
			dagql.InputSpec{
				Name: "module",
				Type: dagql.String(""),
			},
			dagql.InputSpec{
				Name: "filename",
				Type: dagql.String(""),
			},
			dagql.InputSpec{
				Name: "line",
				Type: dagql.Int(0),
			},
			dagql.InputSpec{
				Name: "column",
				Type: dagql.Int(0),
			},
			dagql.InputSpec{
				Name: "url",
				Type: dagql.String(""),
			},
		),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationScalar,
			dagql.DirectiveLocationObject,
			dagql.DirectiveLocationFieldDefinition,
			dagql.DirectiveLocationArgumentDefinition,
			dagql.DirectiveLocationUnion,
			dagql.DirectiveLocationEnum,
			dagql.DirectiveLocationEnumValue,
			dagql.DirectiveLocationInputObject,
		},
	},
	{
		Name:        "enumValue",
		Description: dagql.FormatDescription(`Indicates the underlying value of an enum member.`),
		Args: dagql.NewInputSpecs(
			dagql.InputSpec{
				Name: "value",
				Type: dagql.String(""),
			},
		),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationEnumValue,
		},
	},
	{
		Name:        "defaultPath",
		Description: dagql.FormatDescription(`Indicates that the argument defaults to a contextual path.`),
		Args: dagql.NewInputSpecs(
			dagql.InputSpec{
				Name: "path",
				Type: dagql.String(""),
			},
		),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationArgumentDefinition,
		},
	},
	{
		Name:        "defaultAddress",
		Description: dagql.FormatDescription(`Indicates that the argument defaults to a container address.`),
		Args: dagql.NewInputSpecs(
			dagql.InputSpec{
				Name: "address",
				Type: dagql.String(""),
			},
		),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationArgumentDefinition,
		},
	},
	{
		Name:        "ignorePatterns",
		Description: dagql.FormatDescription(`Filter directory contents using .gitignore-style glob patterns.`),
		Args: dagql.NewInputSpecs(
			dagql.InputSpec{
				Name: "patterns",
				Type: dagql.ArrayInput[dagql.String](nil),
			},
		),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationArgumentDefinition,
		},
	},
	{
		Name: "batch",
		Description: dagql.FormatDescription(
			`Marks a check's argument that takes an enclosing collection only so that the checks of its items can share work, such as one build of all of them.`,
			`The argument is left out of what identifies the check's run, so the check's result must not depend on which items the collection holds.`),
		Args: dagql.NewInputSpecs(),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationArgumentDefinition,
		},
		ViewFilter: AfterVersion(batchArgVersion),
	},
	{
		Name:        "check",
		Description: dagql.FormatDescription(`Indicates that this function is a check.`),
		Args:        dagql.NewInputSpecs(),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationFieldDefinition,
		},
	},
	{
		Name:        "generate",
		Description: dagql.FormatDescription(`Indicates that this function is a generate function.`),
		Args:        dagql.NewInputSpecs(),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationFieldDefinition,
		},
	},
	{
		Name:        "up",
		Description: dagql.FormatDescription(`Indicates that this function returns a service for dagger up.`),
		Args:        dagql.NewInputSpecs(), // none
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationFieldDefinition,
		},
	},
	{
		Name:        "agent",
		Description: dagql.FormatDescription(`EXPERIMENTAL: Agent APIs are likely to change.`, `Indicates that this function is a source of expertise, composed by dagger agent.`),
		Args:        dagql.NewInputSpecs(), // none
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationFieldDefinition,
		},
		ViewFilter: AfterVersion("v1.0.0-0"),
	},
	{
		Name:        "cache",
		Description: dagql.FormatDescription(`Controls the caching behavior of a function.`),
		Args: dagql.NewInputSpecs(
			dagql.InputSpec{
				Name:        "policy",
				Description: dagql.FormatDescription(`The cache policy to use.`),
				Type:        dagql.Optional[core.FunctionCachePolicy]{},
			},
			dagql.InputSpec{
				Name:        "ttl",
				Description: dagql.FormatDescription(`The time-to-live for cached results, as a duration string (e.g. "5m", "1h30s"). Only valid with the Default policy.`),
				Type:        dagql.Optional[dagql.String]{},
			},
		),
		Locations: []dagql.DirectiveLocation{
			dagql.DirectiveLocationFieldDefinition,
		},
	},
}

func (s *moduleSchema) Install(dag *dagql.Server) {
	installCollectionSchema(s, dag)

	for _, directive := range moduleDirectives {
		dag.InstallDirective(directive)
	}

	dagql.Fields[*core.Query]{
		dagql.Func("module", s.module).FollowsFromInputs().
			Doc(`Create a new module.`),

		dagql.Func("typeDef", s.typeDef).FollowsFromInputs().
			Doc(`Create a new TypeDef.`),

		dagql.Func("__loadInputTypeDef", s.loadInputTypeDef).
			Doc(`Load an input TypeDef by name for internal server use.`).
			Args(
				dagql.Arg("name").Doc(`The name of the input type.`),
			),

		// The typedef constructors that normalize a name record the caller's
		// view in their call (View(AllVersion)): it selects the naming rules,
		// so the cache must keep the results apart. See typeDefNamingView.
		dagql.Func("__function", s.internalFunction).FollowsFromInputs(),
		dagql.Func("__functionExact", s.internalFunctionExact).FollowsFromInputs(),
		dagql.Func("__functionArg", s.functionArg).FollowsFromInputs().View(AllVersion),
		dagql.Func("__functionArgExact", s.internalFunctionArg).FollowsFromInputs(),
		dagql.Func("__fieldTypeDef", s.fieldTypeDef).FollowsFromInputs().View(AllVersion),
		dagql.Func("__fieldTypeDefExact", s.internalFieldTypeDef).FollowsFromInputs(),
		dagql.Func("__enumMemberTypeDef", s.enumMemberTypeDef).FollowsFromInputs().View(AllVersion),
		dagql.Func("__enumValueTypeDef", s.enumValueTypeDef).FollowsFromInputs(),
		dagql.Func("__listTypeDef", s.listTypeDef).FollowsFromInputs(),
		dagql.Func("__objectTypeDef", s.objectTypeDef).FollowsFromInputs().View(AllVersion),
		dagql.Func("__interfaceTypeDef", s.interfaceTypeDef).FollowsFromInputs().View(AllVersion),
		dagql.Func("__inputTypeDef", s.inputTypeDef).FollowsFromInputs(),
		dagql.Func("__scalarTypeDef", s.scalarTypeDef).FollowsFromInputs().View(AllVersion),
		dagql.Func("__enumTypeDef", s.enumTypeDef).FollowsFromInputs().View(AllVersion),

		dagql.Func("generatedCode", s.generatedCode).FollowsFromInputs().
			Doc(`Create a code generation result, given a directory containing the generated code.`),

		dagql.Func("function", s.function).FollowsFromInputs().
			View(AllVersion).
			Doc(`Creates a function.`).
			Args(
				dagql.Arg("name").Doc(`Name of the function, in its original format from the implementation language.`),
				dagql.Arg("returnType").Doc(`Return type of the function.`),
			),

		dagql.Func("sourceMap", s.sourceMap).FollowsFromInputs().
			Doc(`Creates source map metadata.`).
			Args(
				dagql.Arg("module").Doc("The source module owning this source map.").Internal(),
				dagql.Arg("filename").Doc("The filename from the module source."),
				dagql.Arg("line").Doc("The line number within the filename."),
				dagql.Arg("column").Doc("The column number within the line."),
			),

		dagql.FuncWithDynamicInputs("currentModule", s.currentModule, s.currentModuleCacheKey).FollowsFromInputs().
			AmbientHandle().
			Doc(`The module currently being served in the session, if any.`),

		// The module whose code it runs is an argument and not the receiver, so
		// that it can be declared to be code. A module's calls then share the
		// container across the sessions that load it, though each load can hold
		// a build of its own. The container outlives them as the runtime a module
		// SDK builds does.
		dagql.NodeFuncWithDynamicInputs("_moduleEntrypointRuntime", s.moduleEntrypointRuntime, s.moduleEntrypointRuntimeInputs).
			WithInput(core.EngineDefaultPlatformImplicitInput).
			IsPersistable().
			Doc(`The container every call of a module runs its process in, with the module installed, built, when its entrypoint declares one.`).
			Args(
				// Both are set by core.ModuleEntrypointRuntime alone, from one
				// module, for a call whose entrypoint declares and takes the
				// runtime: nothing here checks that again.
				dagql.Arg("implementation").Code().Internal().Doc(`The module, scoped to its implementation.`),
				dagql.Arg("module").Volatile().Internal().Doc(`The module as loaded, which the entrypoint runs as. A module of the same implementation can be loaded under another name, by another client. What the two can differ in that the container can depend on is in the call's key.`),
			),

		dagql.Func("currentTypeDefs", s.currentTypeDefs).
			WithInput(dagql.CurrentSchemaInput).
			Args(
				dagql.Arg("returnAllTypes").Doc(`Return the full referenced typedef closure instead of only top-level served typedefs.`).
					View(AfterVersion("v0.21.0")),
				dagql.Arg("hideCore").Doc(
					`Strip core API functions from the Query type, leaving only module-sourced functions (constructors, workspace main proxies, etc.).`,
					`Core types (Container, Directory, etc.) are kept so return types and method chaining still work.`,
				),
			).
			Doc(`The TypeDef representations of the objects currently being served in the session.`),

		dagql.Func("currentFunctionCall", s.currentFunctionCall).
			WithInput(dagql.PerClientInput).
			CallIdentity().
			Doc(`The FunctionCall context that the SDK caller is currently executing in.`,
				`If the caller is not currently executing in a function, this will
				return an error.`),

		dagql.Func("serveModule", s.serveModule).
			View(AfterVersion("v1.0.0-0")).
			DoNotCache(`Mutates the calling session's global schema.`).
			ClientEffect().
			Doc(`Load the module at the given address and serve its API in the current session.`,
				`A local address resolves against the caller's workspace, so a generated
				client can serve the module it is bound to without reaching for the
				workspace itself.`).
			Args(
				dagql.Arg("address").Doc(
					`A module address, or an explicit path into the caller's workspace.`,
					`Absolute paths (e.g. "/.dagger/modules/hello") resolve from the workspace root, relative ones (e.g. "./hello") from the workspace cwd.`,
					`Installed module names are not accepted.`),
				dagql.Arg("refPin").Doc(`The pinned version of a remote module address.`),
			),
	}.Install(dag)

	// currentNode returns the object that received the current module function
	// call, as the universal Node interface — so a module can reference itself
	// (e.g. to bind its own methods as tools via LLM.withTools) without
	// reconstructing a fresh instance. It reads the receiver threaded onto the
	// active FunctionCall (ModuleFunction.Call sets FunctionCall.parentTyped).
	// DoNotCache: it depends on the ambient call context; a statically typed
	// caller (Dang) forces it to a concrete id at the call site, so it need not
	// be reproducible as a lazy call.
	dag.Root().ObjectType().Extend(
		dagql.FieldSpec{
			Name: "currentNode",
			Description: "The object that received the current module function call, as a Node. " +
				"Errors when there is no current call, or the call is top-level (e.g. a module constructor).",
			Type:       nodeInterfaceType{},
			Args:       dagql.NewInputSpecs(),
			DoNotCache: "Depends on the ambient module function call context.",
			ViewFilter: AfterVersion("v1.0.0-0"),
			// the receiver of the call is what the call's own key and slots fix
			ReadMetadata: dagql.ReadMetadata{CallIdentity: true},
		},
		func(ctx context.Context, _ dagql.AnyResult, _ map[string]dagql.Input) (dagql.AnyResult, error) {
			query, err := core.CurrentQuery(ctx)
			if err != nil {
				return nil, err
			}
			fnCall, err := query.CurrentFunctionCall(ctx)
			if err != nil {
				return nil, err
			}
			node := fnCall.ParentTyped()
			if node == nil {
				return nil, fmt.Errorf("currentNode: the current call has no receiving object (top-level or constructor call)")
			}
			return node, nil
		},
	)

	dagql.Fields[*core.FunctionCall]{
		dagql.Func("returnValue", s.functionCallReturnValue).
			WithInput(dagql.PerClientInput).
			DoNotCache("Imperatively records the active function call result.").
			Doc(`Set the return value of the function call to the provided value.`).
			Args(
				dagql.Arg("value").Doc(`JSON serialization of the return value.`),
			),
		dagql.Func("returnError", s.functionCallReturnError).
			WithInput(dagql.PerClientInput).
			DoNotCache("Imperatively records the active function call result.").
			Doc(`Return an error from the function.`).
			Args(
				dagql.Arg("error").Doc(`The error to return.`),
			),
	}.Install(dag)

	// introspectionSchemaJson is introspectionSchemaJSON in views before
	// engine.IdentifierCasingVersion.
	moduleIntrospectionSchemaJSONField := dagql.Func("introspectionSchemaJson", s.moduleIntrospectionSchemaJSON).
		Doc(`The introspection schema JSON file for this module.`,
			`This file represents the schema visible to the module's source code, including all core types and those from the dependencies.`,
			`Note: this is in the context of a module, so some core types may be hidden.`)

	dagql.Fields[*core.Module]{
		dagql.Func("contextSource", func(_ context.Context, mod *core.Module, _ struct{}) (dagql.Nullable[dagql.ObjectResult[*core.ModuleSource]], error) {
			return mod.ContextSource, nil
		}).View(AfterVersion("v1.0.0-0")).Doc("The source used to resolve contextual files and directories, when different from source."),
		// sync is used by external dependencies like daggerverse
		Syncer[*core.Module]().
			Doc(`Forces evaluation of the module, including any loading into the engine and associated validation.`),

		dagql.Func("dependencies", s.moduleDependencies).
			Doc(`The dependencies of the module.`),

		casedField(moduleIntrospectionSchemaJSONField),
		legacyField(moduleIntrospectionSchemaJSONField, "introspectionSchemaJSON"),

		dagql.NodeFunc("generatedContextDirectory", s.moduleGeneratedContextDirectory).
			Doc(`The generated files and directories made on top of the module source's context directory.`),

		dagql.Func("userDefaults", s.moduleUserDefaults).
			Doc(`User-defined default values, loaded from local .env files.`),

		dagql.Func("withDescription", s.moduleWithDescription).FollowsFromInputs().
			Doc(`Retrieves the module with the given description`).
			Args(
				dagql.Arg("description").Doc(`The description to set`),
			),

		dagql.Func("withObject", s.moduleWithObject).FollowsFromInputs().
			Doc(`This module plus the given Object type and associated functions.`),

		dagql.Func("withInterface", s.moduleWithInterface).FollowsFromInputs().
			Doc(`This module plus the given Interface type and associated functions`),

		dagql.Func("withEnum", s.moduleWithEnum).FollowsFromInputs().
			Doc(`This module plus the given Enum type and associated values`),

		dagql.Func("runtime", s.moduleRuntime).
			IsPersistable().
			Doc(`The container that runs the module's entrypoint. It will fail to execute if the module doesn't compile.`),

		dagql.NodeFunc("serve", s.moduleServe).
			DoNotCache(`Mutates the calling session's global schema.`).
			Doc(`Serve a module's API in the current session.`,
				`Note: this can only be called once per session. In the future, it could return a stream or service to remove the side effect.`).
			Args(
				dagql.Arg("includeDependencies").Doc("Expose the dependencies of this module to the client"),
				dagql.Arg("main").Doc("Install the module as the workspace main, promoting its main-object methods onto the Query root"),
				dagql.Arg("entrypoint").Deprecated("Use main.").Doc("Compatibility alias for main."),
			),

		dagql.NodeFunc("_implementationScoped", s.moduleImplementationScoped).
			Doc(`The module object scoped to implementation identity only, i.e. source code and dependency content rather than client-specific provenance.`),

		dagql.NodeFunc("_prebuild", s.modulePrebuild).
			View(AfterVersion("v1.0.0-beta.26")).
			Doc(`The file every call of the module builds on, such as its compiled binary, when its SDK declares one: the same result its calls build.`).
			Args(
				dagql.Arg("platform").Doc(`The platform of the engine whose calls build on it, when not this engine's, such as an engine image's of another platform.`),
			),

		dagql.NodeFunc("_runtimeImage", s.moduleRuntimeImage).
			View(AfterVersion("v1.0.0-beta.26")).
			Doc(`The image every call of the module runs its process in, when its SDK declares one: the same result its calls start from.`).
			Args(
				dagql.Arg("platform").Doc(`The platform of the engine whose calls start from it, when not this engine's, such as an engine image's of another platform.`),
			),
	}.Install(dag)

	dagql.Fields[*core.CurrentModule]{
		dagql.NodeFunc("contextDirectory", s.currentModuleContextDirectory).
			StaticImplementationField().
			View(AfterVersion("v1.0.0-0")).
			Doc(`The module's context directory loaded into the engine (plus any generated code that may have been created).`,
				`It holds the module's source code and every other file the engine loaded for the module, at their paths relative to the context root. Use sourceSubpath to locate the source code in it.`),

		dagql.Func("dependencies", s.currentModuleDependencies).
			Doc(`The dependencies of the module.`),

		dagql.NodeFunc("generatedContextDirectory", s.currentModuleGeneratedContextDirectory).
			StaticImplementationField().
			Doc("The generated files and directories made on top of the module source's context directory."),

		dagql.FuncWithDynamicInputs("gitRef", s.currentModuleGitRef, s.currentModuleNamingCacheKey).
			View(AfterVersion("v1.0.0-beta.29")).
			Doc(`The Git ref of the module's source: the resolved commit of a Git source, or the HEAD of the repository that contains a local source. Null for a Directory source, or a local source outside a Git repository.`,
				`Its asRepository pins HEAD to that commit. For a local source, the repository holds the whole checkout, including files the module does not load, so asRepository.uncommitted lists the uncommitted changes of the whole checkout.`,
				`For a Git source loaded from a private remote, asRepository and tree are read without the credentials of the client that loaded the module and may fail to authenticate; commitSha needs none.`,
				`A local repository is read when this field is first selected for a module load, not when the module loads: a file changed in between can differ from the module's contextDirectory.`,
				`A function result cached across sessions is not recomputed when the repository changes: use the PER_SESSION or NEVER cache policy for a function that returns what it reads from this field.`),

		dagql.Func("name", s.currentModuleName).
			StaticImplementationField().
			Doc(`The name of the module being executed in`),

		dagql.FuncWithDynamicInputs("naming", s.currentModuleNaming, s.currentModuleNamingCacheKey).FollowsFromInputs().
			StaticImplementationField().
			View(AfterVersion("v1.0.0-beta.26")).
			Experimental(identifierExperimental).
			Doc(`The names the engine gives this module's own declarations: the same as its source's ModuleSource.naming, for module runtimes, which have no ModuleSource.`,
				`It answers for the module under its own name (ModuleSource.moduleName), by the naming rules of the version the module is named by. A workspace or toolchain that loads the module under another name namespaces its types under that name instead, which this doesn't reflect.`),

		dagql.NodeFunc("source", s.currentModuleSource).
			StaticImplementationField().
			Doc(`The directory containing the module's source code loaded into the engine (plus any generated code that may have been created).`),

		dagql.Func("sourceSubpath", s.currentModuleSourceSubpath).
			StaticImplementationField().
			View(AfterVersion("v1.0.0-0")).
			Doc(`The path to the directory containing the module's source code, relative to the context directory.`),

		dagql.NodeFunc("workdir", s.currentModuleWorkdir).
			WithInput(dagql.PerClientInput).
			Doc(`Load a directory from the module's scratch working directory, including any changes that may have been made to it during module function execution.`).
			Args(
				dagql.Arg("path").Doc(`Location of the directory to access (e.g., ".").`),
				dagql.Arg("exclude").Doc(`Exclude artifacts that match the given pattern (e.g., ["node_modules/", ".git*"]).`),
				dagql.Arg("include").Doc(`Include only artifacts that match the given pattern (e.g., ["app/", "package.*"]).`),
				dagql.Arg("gitignore").Doc(`Apply .gitignore filter rules inside the directory`),
			),

		dagql.NodeFunc("workdirFile", s.currentModuleWorkdirFile).
			WithInput(dagql.PerClientInput).
			Doc(`Load a file from the module's scratch working directory, including any changes that may have been made to it during module function execution.Load a file from the module's scratch working directory, including any changes that may have been made to it during module function execution.`).
			Args(
				dagql.Arg("path").Doc(`Location of the file to retrieve (e.g., "README.md").`),
			),
	}.Install(dag)

	dagql.Fields[*core.Function]{
		dagql.Func("withDescription", s.functionWithDescription).FollowsFromInputs().
			Doc(`Returns the function with the given doc string.`).
			Args(
				dagql.Arg("description").Doc(`The doc string to set.`),
			),

		dagql.Func("withDeprecated", s.functionWithDeprecated).FollowsFromInputs().
			Doc(`Returns the function with the provided deprecation reason.`).
			Args(
				dagql.Arg("reason").Doc(`Reason or migration path describing the deprecation.`),
			),

		dagql.Func("withCheck", s.functionWithCheck).FollowsFromInputs().
			Doc(`Returns the function with a flag indicating it's a check.`),

		dagql.Func("withGenerator", s.functionWithGenerator).FollowsFromInputs().
			Doc(`Returns the function with a flag indicating it's a generator.`),

		dagql.Func("withUp", s.functionWithUp).FollowsFromInputs().
			Doc(`Returns the function with a flag indicating it returns a service for dagger up.`),

		dagql.Func("withAgent", s.functionWithAgent).FollowsFromInputs().
			Experimental("Agent APIs are likely to change.").
			View(AfterVersion("v1.0.0-0")).
			Doc(`Returns the function with a flag indicating it is a source of expertise.`),

		dagql.Func("withSourceMap", s.functionWithSourceMap).FollowsFromInputs().
			Doc(`Returns the function with the given source map.`).
			Args(
				dagql.Arg("sourceMap").Doc(`The source map for the function definition.`),
			),

		dagql.Func("withArg", s.functionWithArg).FollowsFromInputs().
			View(AllVersion).
			Doc(`Returns the function with the provided argument`).
			Args(
				dagql.Arg("name").Doc(`The name of the argument`),
				dagql.Arg("typeDef").Doc(`The type of the argument`),
				dagql.Arg("description").Doc(`A doc string for the argument, if any`),
				dagql.Arg("defaultValue").Doc(`A default value to use for this argument if not explicitly set by the caller, if any`),
				dagql.Arg("defaultPath").Doc(`If the argument is a Directory or File type, default to load path from context directory, relative to root directory.`),
				dagql.Arg("ignore").Doc(`Patterns to ignore when loading the contextual argument value.`),
				dagql.Arg("sourceMap").Doc(`The source map for the argument definition.`),
				dagql.Arg("deprecated").Doc(`If deprecated, the reason or migration path.`),
				// Named so that batch comes after it, which keeps the position
				// of each argument for SDKs that pass them by position.
				dagql.Arg("defaultAddress"),
				dagql.Arg("batch").View(AfterVersion(batchArgVersion)).
					Doc(`Marks a check's required argument of an enclosing collection as one the check takes only to share work with its other items. It is left out of what identifies the check's run, so the result must not depend on which items it holds.`),
			),

		dagql.Func("withCachePolicy", s.functionWithCachePolicy).FollowsFromInputs().
			Doc(`Returns the function updated to use the provided cache policy.`).
			Args(
				dagql.Arg("policy").Doc(`The cache policy to use.`),
				dagql.Arg("timeToLive").Doc(`The TTL for the cache policy, if applicable. Provided as a duration string, e.g. "5m", "1h30s".`),
			),
		dagql.Func("__withReturnType", s.functionWithReturnType).FollowsFromInputs(),
		dagql.Func("__withSourceMap", s.functionWithSourceMapResult).FollowsFromInputs(),
		dagql.Func("__withArg", s.functionWithArgResult).FollowsFromInputs(),
		dagql.Func("__asConstructor", s.functionAsConstructor).FollowsFromInputs(),
	}.Install(dag)

	dagql.Fields[*core.Function]{
		dagql.Func("args", s.functionArgs).
			DoNotCache("simple field selection").
			Doc(`Arguments accepted by the function, if any.`),
		dagql.Func("returnType", s.functionReturnType).
			DoNotCache("simple field selection").
			View(AllVersion).
			Doc(`The type returned by the function.`),
	}.Install(dag)

	dagql.Fields[*core.FunctionArg]{
		dagql.Func("__withTypeDef", s.functionArgWithTypeDef).FollowsFromInputs(),
		dagql.Func("__withSourceMap", s.functionArgWithSourceMap).FollowsFromInputs(),
		dagql.Func("__withDefaultValue", s.functionArgWithDefaultValue).FollowsFromInputs(),
		dagql.Func("__withDefaultPath", s.functionArgWithDefaultPath).FollowsFromInputs(),
		dagql.Func("__withDefaultAddress", s.functionArgWithDefaultAddress).FollowsFromInputs(),
		dagql.Func("__withIgnore", s.functionArgWithIgnore).FollowsFromInputs(),
	}.Install(dag)

	dagql.Fields[*core.FunctionArg]{
		dagql.Func("typeDef", s.functionArgTypeDef).
			DoNotCache("simple field selection").
			Doc(`The type of the argument.`),
		dagql.Func("batch", s.functionArgBatch).
			View(AfterVersion(batchArgVersion)).
			DoNotCache("simple field selection").
			Doc(`Whether the argument is left out of what identifies a check's run, which takes it only to share work.`),
	}.Install(dag)

	dagql.Fields[*core.FunctionCallArgValue]{}.Install(dag)

	dagql.Fields[*core.SourceMap]{}.Install(dag)
	// Installed after the struct's own fields, so url stays the last one.
	dagql.Fields[*core.SourceMap]{
		dagql.NodeFuncWithDynamicInputs("url", s.sourceMapURL, s.sourceMapURLCacheKey).
			Doc(`The URL to the file, if any. This can be used to link to the source map in the browser.`),
	}.Install(dag)

	dagql.Fields[*core.TypeDef]{
		dagql.Func("withOptional", s.typeDefWithOptional).FollowsFromInputs().
			Doc(`Sets whether this type can be set to null.`),

		dagql.Func("withKind", s.typeDefWithKind).FollowsFromInputs().
			Doc(`Sets the kind of the type.`),

		dagql.Func("withScalar", s.typeDefWithScalar).FollowsFromInputs().
			View(AllVersion).
			Doc(`Returns a TypeDef of kind Scalar with the provided name.`).
			Args(
				dagql.Arg("sourceModuleName").Doc(`The module owning this scalar type.`).Internal(),
			),

		dagql.Func("withListOf", s.typeDefWithListOf).FollowsFromInputs().
			Doc(`Returns a TypeDef of kind List with the provided type for its elements.`),

		dagql.Func("withObject", s.typeDefWithObject).FollowsFromInputs().
			View(AllVersion).
			Doc(`Returns a TypeDef of kind Object with the provided name.`,
				`Note that an object's fields and functions may be omitted if the
				intent is only to refer to an object. This is how functions are able to
				return their own object, or any other circular reference.`).
			Args(
				dagql.Arg("sourceModuleName").Doc(`The module owning this object type.`).Internal(),
			),

		dagql.Func("withInterface", s.typeDefWithInterface).FollowsFromInputs().
			View(AllVersion).
			Doc(`Returns a TypeDef of kind Interface with the provided name.`).
			Args(
				dagql.Arg("sourceModuleName").Doc(`The module owning this interface type.`).Internal(),
			),

		dagql.Func("withField", s.typeDefWithObjectField).FollowsFromInputs().
			View(AllVersion).
			Doc(`Adds a static field for an Object TypeDef, failing if the type is not an object.`).
			Args(
				dagql.Arg("name").Doc(`The name of the field in the object`),
				dagql.Arg("typeDef").Doc(`The type of the field`),
				dagql.Arg("description").Doc(`A doc string for the field, if any`),
				dagql.Arg("sourceMap").Doc(`The source map for the field definition.`),
				dagql.Arg("deprecated").Doc(`If deprecated, the reason or migration path.`),
			),

		dagql.Func("withFunction", s.typeDefWithFunction).FollowsFromInputs().
			Doc(`Adds a function for an Object or Interface TypeDef, failing if the type is not one of those kinds.`),

		dagql.Func("withConstructor", s.typeDefWithObjectConstructor).FollowsFromInputs().
			Doc(`Adds a function for constructing a new instance of an Object TypeDef, failing if the type is not an object.`),

		dagql.Func("withEnum", s.typeDefWithEnum).FollowsFromInputs().
			View(AllVersion).
			Doc(`Returns a TypeDef of kind Enum with the provided name.`,
				`Note that an enum's values may be omitted if the intent is only to refer to an enum.
				This is how functions are able to return their own, or any other circular reference.`).
			Args(
				dagql.Arg("name").Doc(`The name of the enum`),
				dagql.Arg("description").Doc(`A doc string for the enum, if any`),
				dagql.Arg("sourceMap").Doc(`The source map for the enum definition.`),
				dagql.Arg("sourceModuleName").Doc(`The module owning this enum type.`).Internal(),
			),

		dagql.Func("withEnumValue", s.typeDefWithEnumValue).FollowsFromInputs().
			Doc(`Adds a static value for an Enum TypeDef, failing if the type is not an enum.`).
			Deprecated("Use `withEnumMember` instead").
			Args(
				dagql.Arg("value").Doc(`The name of the value in the enum`),
				dagql.Arg("description").Doc(`A doc string for the value, if any`),
				dagql.Arg("sourceMap").Doc(`The source map for the enum value definition.`),
				dagql.Arg("deprecated").Doc(`If deprecated, the reason or migration path.`),
			),

		dagql.Func("withEnumMember", s.typeDefWithEnumMember).FollowsFromInputs().
			View(AllVersion).
			Doc(`Adds a static value for an Enum TypeDef, failing if the type is not an enum.`).
			Args(
				dagql.Arg("name").Doc(`The name of the member in the enum`),
				dagql.Arg("value").Doc(`The value of the member in the enum`),
				dagql.Arg("description").Doc(`A doc string for the member, if any`),
				dagql.Arg("sourceMap").Doc(`The source map for the enum member definition.`),
				dagql.Arg("deprecated").Doc(`If deprecated, the reason or migration path.`),
			),
		dagql.Func("__withListTypeDef", s.typeDefWithListTypeDef).FollowsFromInputs(),
		dagql.Func("__withObjectTypeDef", s.typeDefWithObjectTypeDef).FollowsFromInputs(),
		dagql.Func("__withInterfaceTypeDef", s.typeDefWithInterfaceTypeDef).FollowsFromInputs(),
		dagql.Func("__withInputTypeDef", s.typeDefWithInputTypeDef).FollowsFromInputs(),
		dagql.Func("__withScalarTypeDef", s.typeDefWithScalarTypeDef).FollowsFromInputs(),
		dagql.Func("__withEnumTypeDef", s.typeDefWithEnumTypeDef).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.TypeDef]{
		dagql.Func("asList", s.typeDefAsList).
			DoNotCache("simple field selection").
			Doc(`If kind is LIST, the list-specific type definition. If kind is not LIST, this will be null.`),
		dagql.Func("asObject", s.typeDefAsObject).
			DoNotCache("simple field selection").
			Doc(`If kind is OBJECT, the object-specific type definition. If kind is not OBJECT, this will be null.`),
		dagql.Func("asInterface", s.typeDefAsInterface).
			DoNotCache("simple field selection").
			Doc(`If kind is INTERFACE, the interface-specific type definition. If kind is not INTERFACE, this will be null.`),
		dagql.Func("asInput", s.typeDefAsInput).
			DoNotCache("simple field selection").
			Doc(`If kind is INPUT, the input-specific type definition. If kind is not INPUT, this will be null.`),
		dagql.Func("asScalar", s.typeDefAsScalar).
			DoNotCache("simple field selection").
			Doc(`If kind is SCALAR, the scalar-specific type definition. If kind is not SCALAR, this will be null.`),
		dagql.Func("asEnum", s.typeDefAsEnum).
			DoNotCache("simple field selection").
			Doc(`If kind is ENUM, the enum-specific type definition. If kind is not ENUM, this will be null.`),
	}.Install(dag)

	dagql.Fields[*core.ObjectTypeDef]{
		dagql.Func("fields", s.objectTypeDefFields).
			DoNotCache("simple field selection").
			Doc(`Static fields defined on this object, if any.`),
		dagql.Func("functions", s.objectTypeDefFunctions).
			DoNotCache("simple field selection").
			Doc(`Functions defined on this object, if any.`),
		dagql.Func("constructor", s.objectTypeDefConstructor).
			DoNotCache("simple field selection").
			Doc(`The function used to construct new instances of this object, if any.`),
		dagql.Func("__withName", s.objectTypeDefWithName).FollowsFromInputs(),
		dagql.Func("__withSourceMap", s.objectTypeDefWithSourceMap).FollowsFromInputs(),
		dagql.Func("__withSourceModuleName", s.objectTypeDefWithSourceModuleName).FollowsFromInputs(),
		dagql.Func("__withField", s.objectTypeDefWithField).FollowsFromInputs(),
		dagql.Func("__withFunction", s.objectTypeDefWithFunction).FollowsFromInputs(),
		dagql.Func("__withFunctions", s.objectTypeDefWithFunctions).FollowsFromInputs(),
		dagql.Func("__withConstructor", s.objectTypeDefWithConstructor).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.InterfaceTypeDef]{
		dagql.Func("functions", s.interfaceTypeDefFunctions).
			DoNotCache("simple field selection").
			Doc(`Functions defined on this interface, if any.`),
		dagql.Func("__withName", s.interfaceTypeDefWithName).FollowsFromInputs(),
		dagql.Func("__withSourceMap", s.interfaceTypeDefWithSourceMap).FollowsFromInputs(),
		dagql.Func("__withSourceModuleName", s.interfaceTypeDefWithSourceModuleName).FollowsFromInputs(),
		dagql.Func("__withFunction", s.interfaceTypeDefWithFunction).FollowsFromInputs(),
		dagql.Func("__withFunctions", s.interfaceTypeDefWithFunctions).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.InputTypeDef]{
		dagql.Func("fields", s.inputTypeDefFields).
			DoNotCache("simple field selection").
			Doc(`Static fields defined on this input object, if any.`),
		dagql.Func("__withField", s.inputTypeDefWithField).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.FieldTypeDef]{
		dagql.Func("typeDef", s.fieldTypeDefTypeDef).
			DoNotCache("simple field selection").
			Doc(`The type of the field.`),
		dagql.Func("__withTypeDef", s.fieldTypeDefWithTypeDef).FollowsFromInputs(),
		dagql.Func("__withSourceMap", s.fieldTypeDefWithSourceMap).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.ListTypeDef]{
		dagql.Func("elementTypeDef", s.listElementTypeDef).
			DoNotCache("simple field selection").
			Doc(`The type of the elements in the list.`),
		dagql.Func("__withElementTypeDef", s.listTypeDefWithElementTypeDef).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.ScalarTypeDef]{
		dagql.Func("__withName", s.scalarTypeDefWithName).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.EnumTypeDef]{
		dagql.Func("values", s.enumTypeDefValues).
			DoNotCache("simple field selection").
			Deprecated("use members instead").
			Doc(`The members of the enum.`),
		dagql.Func("members", s.enumTypeDefMembers).
			DoNotCache("simple field selection").
			Doc(`The members of the enum.`),
		dagql.Func("__withName", s.enumTypeDefWithName).FollowsFromInputs(),
		dagql.Func("__withSourceMap", s.enumTypeDefWithSourceMap).FollowsFromInputs(),
		dagql.Func("__withSourceModuleName", s.enumTypeDefWithSourceModuleName).FollowsFromInputs(),
		dagql.Func("__withMember", s.enumTypeDefWithMember).FollowsFromInputs(),
	}.Install(dag)
	dagql.Fields[*core.EnumMemberTypeDef]{
		dagql.Func("__withName", s.enumMemberTypeDefWithName).FollowsFromInputs(),
		dagql.Func("__withSourceMap", s.enumMemberTypeDefWithSourceMap).FollowsFromInputs(),
	}.Install(dag)
}

func (s *moduleSchema) loadInputTypeDef(ctx context.Context, self *core.Query, args struct {
	Name string
}) (*core.TypeDef, error) {
	deps, err := self.CurrentServedDeps(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get current module: %w", err)
	}
	dag, err := deps.Schema(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get current schema: %w", err)
	}
	typeDefs, err := deps.TypeDefs(ctx, dag)
	if err != nil {
		return nil, err
	}
	for _, typeDef := range typeDefs {
		if typeDef.Self() == nil || typeDef.Self().Kind != core.TypeDefKindInput || !typeDef.Self().AsInput.Valid {
			continue
		}
		if typeDef.Self().AsInput.Value.Self().Name == args.Name {
			return typeDef.Self(), nil
		}
	}
	return nil, fmt.Errorf("input type %q not found", args.Name)
}

func (s *moduleSchema) typeDef(ctx context.Context, _ *core.Query, args struct{}) (*core.TypeDef, error) {
	return &core.TypeDef{}, nil
}

func (s *moduleSchema) functionArg(ctx context.Context, _ *core.Query, args struct {
	Name           string
	TypeDef        core.TypeDefID
	Description    string    `default:""`
	DefaultValue   core.JSON `default:""`
	DefaultPath    string    `default:""`
	DefaultAddress string    `default:""`
	Ignore         []string  `default:"[]"`
	SourceMap      dagql.Optional[core.SourceMapID]
	Deprecated     *string
	Batch          bool `default:"false"`
}) (*core.FunctionArg, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	typeDef, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode arg type: %w", err)
	}
	if args.DefaultPath != "" || args.DefaultAddress != "" {
		typeDef, err = s.withOptional(ctx, dag, typeDef)
		if err != nil {
			return nil, fmt.Errorf("failed to optionalize arg type: %w", err)
		}
	}
	arg := core.NamerFromContext(ctx).NewFunctionArg(args.Name, typeDef, args.Description, args.DefaultValue, args.DefaultPath, args.DefaultAddress, args.Ignore, args.Deprecated)
	arg.Batch = args.Batch
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	if sourceMap.Self() != nil {
		arg.SourceMap = dagql.NonNull(sourceMap)
	}
	return arg, nil
}

func (s *moduleSchema) internalFunctionArg(ctx context.Context, _ *core.Query, args struct {
	Name           string
	TypeDef        core.TypeDefID
	Description    string    `default:""`
	DefaultValue   core.JSON `default:""`
	DefaultPath    string    `default:""`
	DefaultAddress string    `default:""`
	Ignore         []string  `default:"[]"`
	SourceMap      dagql.Optional[core.SourceMapID]
	Deprecated     *string
	Batch          bool `default:"false"`
}) (*core.FunctionArg, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	typeDef, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode arg type: %w", err)
	}
	if args.DefaultPath != "" || args.DefaultAddress != "" {
		typeDef, err = s.withOptional(ctx, dag, typeDef)
		if err != nil {
			return nil, fmt.Errorf("failed to optionalize arg type: %w", err)
		}
	}
	arg := &core.FunctionArg{
		Name:           args.Name,
		Description:    args.Description,
		TypeDef:        typeDef,
		DefaultValue:   args.DefaultValue,
		DefaultPath:    args.DefaultPath,
		DefaultAddress: args.DefaultAddress,
		Ignore:         args.Ignore,
		Deprecated:     args.Deprecated,
		OriginalName:   args.Name,
		Batch:          args.Batch,
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	if sourceMap.Self() != nil {
		arg.SourceMap = dagql.NonNull(sourceMap)
	}
	return arg, nil
}

func (s *moduleSchema) fieldTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name        string
	TypeDef     core.TypeDefID
	Description string `default:""`
	SourceMap   dagql.Optional[core.SourceMapID]
	Deprecated  *string
}) (*core.FieldTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	typeDef, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode field type: %w", err)
	}
	field := core.NamerFromContext(ctx).NewFieldTypeDef(args.Name, typeDef, args.Description, args.Deprecated)
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	if sourceMap.Self() != nil {
		field.SourceMap = dagql.NonNull(sourceMap)
	}
	return field, nil
}

func (s *moduleSchema) internalFieldTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name        string
	TypeDef     core.TypeDefID
	Description string `default:""`
	SourceMap   dagql.Optional[core.SourceMapID]
	Deprecated  *string
}) (*core.FieldTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	typeDef, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode field type: %w", err)
	}
	field := &core.FieldTypeDef{
		Name:         args.Name,
		Description:  args.Description,
		TypeDef:      typeDef,
		Deprecated:   args.Deprecated,
		OriginalName: args.Name,
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	if sourceMap.Self() != nil {
		field.SourceMap = dagql.NonNull(sourceMap)
	}
	return field, nil
}

func (s *moduleSchema) enumMemberTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name        string
	Value       string `default:""`
	Description string `default:""`
	SourceMap   dagql.Optional[core.SourceMapID]
	Deprecated  *string
}) (*core.EnumMemberTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return core.NamerFromContext(ctx).NewEnumMemberTypeDef(args.Name, args.Value, args.Description, args.Deprecated, sourceMap), nil
}

func (s *moduleSchema) enumValueTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name        string
	Value       string `default:""`
	Description string `default:""`
	SourceMap   dagql.Optional[core.SourceMapID]
	Deprecated  *string
}) (*core.EnumMemberTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return core.NewEnumValueTypeDef(args.Name, args.Value, args.Description, args.Deprecated, sourceMap), nil
}

func (s *moduleSchema) listTypeDef(ctx context.Context, _ *core.Query, args struct {
	ElementTypeDef core.TypeDefID
}) (*core.ListTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	elem, err := args.ElementTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode element type: %w", err)
	}
	return &core.ListTypeDef{ElementTypeDef: elem}, nil
}

func (s *moduleSchema) objectTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name             string
	Description      string `default:""`
	SourceMap        dagql.Optional[core.SourceMapID]
	Deprecated       *string
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.ObjectTypeDef, error) {
	obj := core.NamerFromContext(ctx).NewObjectTypeDef(args.Name, args.Description, args.Deprecated)
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	if sourceMap.Self() != nil {
		obj.SourceMap = dagql.NonNull(sourceMap)
	}
	if args.SourceModuleName.Valid {
		obj.SourceModuleName = string(args.SourceModuleName.Value)
	}
	return obj, nil
}

func (s *moduleSchema) interfaceTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name             string
	Description      string `default:""`
	SourceMap        dagql.Optional[core.SourceMapID]
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.InterfaceTypeDef, error) {
	iface := core.NamerFromContext(ctx).NewInterfaceTypeDef(args.Name, args.Description)
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	if sourceMap.Self() != nil {
		iface.SourceMap = dagql.NonNull(sourceMap)
	}
	if args.SourceModuleName.Valid {
		iface.SourceModuleName = string(args.SourceModuleName.Value)
	}
	return iface, nil
}

func (s *moduleSchema) inputTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name string
}) (*core.InputTypeDef, error) {
	return &core.InputTypeDef{Name: args.Name}, nil
}

func (s *moduleSchema) withOptional(
	ctx context.Context,
	dag *dagql.Server,
	inst dagql.ObjectResult[*core.TypeDef],
) (dagql.ObjectResult[*core.TypeDef], error) {
	if err := dag.Select(ctx, inst, &inst, dagql.Selector{
		Field: "withOptional",
		Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(true)}},
	}); err != nil {
		return inst, fmt.Errorf("optionalize typedef: %w", err)
	}
	return inst, nil
}

func (s *moduleSchema) scalarTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name             string
	Description      string                       `default:""`
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.ScalarTypeDef, error) {
	scalar := core.NamerFromContext(ctx).NewScalarTypeDef(args.Name, args.Description)
	if args.SourceModuleName.Valid {
		scalar.SourceModuleName = string(args.SourceModuleName.Value)
	}
	return scalar, nil
}

func (s *moduleSchema) enumTypeDef(ctx context.Context, _ *core.Query, args struct {
	Name             string
	Description      string `default:""`
	SourceMap        dagql.Optional[core.SourceMapID]
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.EnumTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	enum := core.NamerFromContext(ctx).NewEnumTypeDef(args.Name, args.Description, sourceMap)
	if args.SourceModuleName.Valid {
		enum.SourceModuleName = string(args.SourceModuleName.Value)
	}
	return enum, nil
}

func (s *moduleSchema) typeDefWithOptional(ctx context.Context, def *core.TypeDef, args struct {
	Optional bool
}) (*core.TypeDef, error) {
	return def.WithOptional(args.Optional), nil
}

func (s *moduleSchema) typeDefWithKind(ctx context.Context, def *core.TypeDef, args struct {
	Kind core.TypeDefKind
}) (*core.TypeDef, error) {
	return def.WithKind(args.Kind), nil
}

func (s *moduleSchema) typeDefWithScalar(ctx context.Context, def *core.TypeDef, args struct {
	Name             string
	Description      string                       `default:""`
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.TypeDef, error) {
	if args.Name == "" {
		return nil, fmt.Errorf("scalar type def must have a name")
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	var scalar dagql.ObjectResult[*core.ScalarTypeDef]
	if err := dag.Select(ctx, dag.Root(), &scalar, dagql.Selector{
		Field: "__scalarTypeDef",
		View:  typeDefNamingView(ctx),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "sourceModuleName", Value: dagql.Opt(args.SourceModuleName.Value)},
		},
	}); err != nil {
		return nil, err
	}
	return def.WithScalar(scalar), nil
}

func (s *moduleSchema) typeDefWithListOf(ctx context.Context, def *core.TypeDef, args struct {
	ElementType core.TypeDefID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	elemType, err := args.ElementType.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode element type: %w", err)
	}
	elemTypeID, err := elemType.ID()
	if err != nil {
		return nil, fmt.Errorf("failed to get element type id: %w", err)
	}
	var list dagql.ObjectResult[*core.ListTypeDef]
	if err := dag.Select(ctx, dag.Root(), &list, dagql.Selector{
		Field: "__listTypeDef",
		Args: []dagql.NamedInput{
			{Name: "elementTypeDef", Value: dagql.NewID[*core.TypeDef](elemTypeID)},
		},
	}); err != nil {
		return nil, err
	}
	return def.WithListOf(list), nil
}

func (s *moduleSchema) typeDefWithObject(ctx context.Context, def *core.TypeDef, args struct {
	Name             string
	Description      string `default:""`
	SourceMap        dagql.Optional[core.SourceMapID]
	Deprecated       *string
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.TypeDef, error) {
	if args.Name == "" {
		return nil, fmt.Errorf("object type def must have a name")
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	var obj dagql.ObjectResult[*core.ObjectTypeDef]
	if err := dag.Select(ctx, dag.Root(), &obj, dagql.Selector{
		Field: "__objectTypeDef",
		View:  typeDefNamingView(ctx),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "sourceMap", Value: optID(sourceMap)},
			{Name: "deprecated", Value: optString(args.Deprecated)},
			{Name: "sourceModuleName", Value: dagql.Opt(args.SourceModuleName.Value)},
		},
	}); err != nil {
		return nil, err
	}
	return def.WithObject(obj), nil
}

//nolint:dupl // symmetric with typeDefWithEnum; sharing hides the Interface vs Enum kinds
func (s *moduleSchema) typeDefWithInterface(ctx context.Context, def *core.TypeDef, args struct {
	Name             string
	Description      string `default:""`
	SourceMap        dagql.Optional[core.SourceMapID]
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.TypeDef, error) {
	if args.Name == "" {
		return nil, fmt.Errorf("interface type def must have a name")
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	var iface dagql.ObjectResult[*core.InterfaceTypeDef]
	if err := dag.Select(ctx, dag.Root(), &iface, dagql.Selector{
		Field: "__interfaceTypeDef",
		View:  typeDefNamingView(ctx),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "sourceMap", Value: optID(sourceMap)},
			{Name: "sourceModuleName", Value: dagql.Opt(args.SourceModuleName.Value)},
		},
	}); err != nil {
		return nil, err
	}
	return def.WithInterface(iface), nil
}

func (s *moduleSchema) typeDefWithObjectField(ctx context.Context, def *core.TypeDef, args struct {
	Name        string
	TypeDef     core.TypeDefID
	Description string `default:""`
	SourceMap   dagql.Optional[core.SourceMapID]
	Deprecated  *string
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	fieldType, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode element type: %w", err)
	}
	fieldTypeID, err := fieldType.ID()
	if err != nil {
		return nil, fmt.Errorf("failed to get field type id: %w", err)
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	var field dagql.ObjectResult[*core.FieldTypeDef]
	if err := dag.Select(ctx, dag.Root(), &field, dagql.Selector{
		Field: "__fieldTypeDef",
		View:  typeDefNamingView(ctx),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "typeDef", Value: dagql.NewID[*core.TypeDef](fieldTypeID)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "sourceMap", Value: optID(sourceMap)},
			{Name: "deprecated", Value: optString(args.Deprecated)},
		},
	}); err != nil {
		return nil, err
	}
	var obj dagql.ObjectResult[*core.ObjectTypeDef]
	if err := dag.Select(ctx, def.AsObject.Value, &obj, dagql.Selector{
		Field: "__withField",
		Args:  []dagql.NamedInput{{Name: "field", Value: idInput(field)}},
	}); err != nil {
		return nil, err
	}
	return def.WithObject(obj), nil
}

func (s *moduleSchema) typeDefWithFunction(ctx context.Context, def *core.TypeDef, args struct {
	Function core.FunctionID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	fn, err := args.Function.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode element type: %w", err)
	}
	var err2 error
	switch def.Kind {
	case core.TypeDefKindObject:
		var obj dagql.ObjectResult[*core.ObjectTypeDef]
		if err2 = dag.Select(ctx, def.AsObject.Value, &obj, dagql.Selector{
			Field: "__withFunction",
			Args:  []dagql.NamedInput{{Name: "function", Value: idInput(fn)}},
		}); err2 != nil {
			return nil, err2
		}
		return def.WithObject(obj), nil
	case core.TypeDefKindInterface:
		var iface dagql.ObjectResult[*core.InterfaceTypeDef]
		if err2 = dag.Select(ctx, def.AsInterface.Value, &iface, dagql.Selector{
			Field: "__withFunction",
			Args:  []dagql.NamedInput{{Name: "function", Value: idInput(fn)}},
		}); err2 != nil {
			return nil, err2
		}
		return def.WithInterface(iface), nil
	default:
		return nil, fmt.Errorf("cannot add function to type: %s", def.Kind)
	}
}

func (s *moduleSchema) typeDefWithObjectConstructor(ctx context.Context, def *core.TypeDef, args struct {
	Function core.FunctionID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	inst, err := args.Function.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode element type: %w", err)
	}
	var fn dagql.ObjectResult[*core.Function]
	if err := dag.Select(ctx, inst, &fn, dagql.Selector{Field: "__asConstructor"}); err != nil {
		return nil, err
	}
	var obj dagql.ObjectResult[*core.ObjectTypeDef]
	if err := dag.Select(ctx, def.AsObject.Value, &obj, dagql.Selector{
		Field: "__withConstructor",
		Args:  []dagql.NamedInput{{Name: "function", Value: idInput(fn)}},
	}); err != nil {
		return nil, err
	}
	return def.WithObject(obj), nil
}

//nolint:dupl // symmetric with typeDefWithInterface; sharing hides the Enum vs Interface kinds
func (s *moduleSchema) typeDefWithEnum(ctx context.Context, def *core.TypeDef, args struct {
	Name             string
	Description      string `default:""`
	SourceMap        dagql.Optional[core.SourceMapID]
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.TypeDef, error) {
	if args.Name == "" {
		return nil, fmt.Errorf("enum type def must have a name")
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	var enum dagql.ObjectResult[*core.EnumTypeDef]
	if err := dag.Select(ctx, dag.Root(), &enum, dagql.Selector{
		Field: "__enumTypeDef",
		View:  typeDefNamingView(ctx),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "sourceMap", Value: optID(sourceMap)},
			{Name: "sourceModuleName", Value: dagql.Opt(args.SourceModuleName.Value)},
		},
	}); err != nil {
		return nil, err
	}
	return def.WithEnum(enum), nil
}

func (s *moduleSchema) typeDefWithEnumValue(ctx context.Context, def *core.TypeDef, args struct {
	Value       string
	Description string `default:""`
	SourceMap   dagql.Optional[core.SourceMapID]
	Deprecated  *string
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	var member dagql.ObjectResult[*core.EnumMemberTypeDef]
	if err := dag.Select(ctx, dag.Root(), &member, dagql.Selector{
		Field: "__enumValueTypeDef",
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Value)},
			{Name: "value", Value: dagql.String(args.Value)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "sourceMap", Value: optID(sourceMap)},
			{Name: "deprecated", Value: optString(args.Deprecated)},
		},
	}); err != nil {
		return nil, err
	}
	var enum dagql.ObjectResult[*core.EnumTypeDef]
	if err := dag.Select(ctx, def.AsEnum.Value, &enum, dagql.Selector{
		Field: "__withMember",
		Args:  []dagql.NamedInput{{Name: "member", Value: idInput(member)}},
	}); err != nil {
		return nil, err
	}
	return def.WithEnum(enum), nil
}

func (s *moduleSchema) typeDefWithEnumMember(ctx context.Context, def *core.TypeDef, args struct {
	Name        string
	Value       string `default:""`
	Description string `default:""`
	SourceMap   dagql.Optional[core.SourceMapID]
	Deprecated  *string
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}

	if !supportEnumMembers(ctx) {
		legacyValue := args.Value
		if legacyValue == "" {
			legacyValue = args.Name
		}
		var member dagql.ObjectResult[*core.EnumMemberTypeDef]
		if err := dag.Select(ctx, dag.Root(), &member, dagql.Selector{
			Field: "__enumValueTypeDef",
			Args: []dagql.NamedInput{
				{Name: "name", Value: dagql.String(args.Name)},
				{Name: "value", Value: dagql.String(legacyValue)},
				{Name: "description", Value: dagql.String(args.Description)},
				{Name: "sourceMap", Value: optID(sourceMap)},
				{Name: "deprecated", Value: optString(args.Deprecated)},
			},
		}); err != nil {
			return nil, err
		}
		var enum dagql.ObjectResult[*core.EnumTypeDef]
		if err := dag.Select(ctx, def.AsEnum.Value, &enum, dagql.Selector{
			Field: "__withMember",
			Args:  []dagql.NamedInput{{Name: "member", Value: idInput(member)}},
		}); err != nil {
			return nil, err
		}
		return def.WithEnum(enum), nil
	}
	var member dagql.ObjectResult[*core.EnumMemberTypeDef]
	if err := dag.Select(ctx, dag.Root(), &member, dagql.Selector{
		Field: "__enumMemberTypeDef",
		View:  typeDefNamingView(ctx),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "value", Value: dagql.String(args.Value)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "sourceMap", Value: optID(sourceMap)},
			{Name: "deprecated", Value: optString(args.Deprecated)},
		},
	}); err != nil {
		return nil, err
	}
	var enum dagql.ObjectResult[*core.EnumTypeDef]
	if err := dag.Select(ctx, def.AsEnum.Value, &enum, dagql.Selector{
		Field: "__withMember",
		Args:  []dagql.NamedInput{{Name: "member", Value: idInput(member)}},
	}); err != nil {
		return nil, err
	}
	return def.WithEnum(enum), nil
}

func (s *moduleSchema) typeDefWithListTypeDef(ctx context.Context, def *core.TypeDef, args struct {
	ListTypeDef core.ListTypeDefID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	list, err := args.ListTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode list type def: %w", err)
	}
	return def.WithListTypeDef(list), nil
}

func (s *moduleSchema) typeDefWithObjectTypeDef(ctx context.Context, def *core.TypeDef, args struct {
	ObjectTypeDef core.ObjectTypeDefID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	obj, err := args.ObjectTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode object type def: %w", err)
	}
	return def.WithObjectTypeDef(obj), nil
}

func (s *moduleSchema) typeDefWithInterfaceTypeDef(ctx context.Context, def *core.TypeDef, args struct {
	InterfaceTypeDef core.InterfaceTypeDefID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	iface, err := args.InterfaceTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode interface type def: %w", err)
	}
	return def.WithInterfaceTypeDef(iface), nil
}

func (s *moduleSchema) typeDefWithInputTypeDef(ctx context.Context, def *core.TypeDef, args struct {
	InputTypeDef core.InputTypeDefID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	input, err := args.InputTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode input type def: %w", err)
	}
	return def.WithInputTypeDef(input), nil
}

func (s *moduleSchema) typeDefWithScalarTypeDef(ctx context.Context, def *core.TypeDef, args struct {
	ScalarTypeDef core.ScalarTypeDefID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	scalar, err := args.ScalarTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode scalar type def: %w", err)
	}
	return def.WithScalarTypeDef(scalar), nil
}

func (s *moduleSchema) typeDefWithEnumTypeDef(ctx context.Context, def *core.TypeDef, args struct {
	EnumTypeDef core.EnumTypeDefID
}) (*core.TypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	enum, err := args.EnumTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode enum type def: %w", err)
	}
	return def.WithEnumTypeDef(enum), nil
}

func supportEnumMembers(ctx context.Context) bool {
	return core.Supports(ctx, "v0.18.11")
}

func (s *moduleSchema) generatedCode(ctx context.Context, _ *core.Query, args struct {
	Code core.DirectoryID
}) (*core.GeneratedCode, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	dir, err := args.Code.Load(ctx, dag)
	if err != nil {
		return nil, err
	}
	return core.NewGeneratedCode(dir), nil
}

func (s *moduleSchema) module(ctx context.Context, query *core.Query, _ struct{}) (*core.Module, error) {
	return query.NewModule(), nil
}

func (s *moduleSchema) function(ctx context.Context, _ *core.Query, args struct {
	Name             string
	ReturnType       core.TypeDefID
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.Function, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	returnType, err := args.ReturnType.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode return type: %w", err)
	}
	fn := core.NamerFromContext(ctx).NewFunction(args.Name, returnType)
	if args.SourceModuleName.Valid {
		fn.SourceModuleName = string(args.SourceModuleName.Value)
	}
	return fn, nil
}

func (s *moduleSchema) internalFunction(ctx context.Context, _ *core.Query, args struct {
	Name             string
	ReturnType       core.TypeDefID
	SourceModuleName dagql.Optional[dagql.String] `internal:"true"`
}) (*core.Function, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	returnType, err := args.ReturnType.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode return type: %w", err)
	}
	fn := &core.Function{
		Name:         args.Name,
		OriginalName: args.Name,
		ReturnType:   returnType,
	}
	if args.SourceModuleName.Valid {
		fn.SourceModuleName = string(args.SourceModuleName.Value)
	}
	return fn, nil
}

// internalFunctionExact builds a function with its description, deprecation
// and arguments in one call, for definitions built from an existing schema.
func (s *moduleSchema) internalFunctionExact(ctx context.Context, _ *core.Query, args struct {
	Name        string
	ReturnType  core.TypeDefID
	Description string `default:""`
	Deprecated  *string
	Args        []core.FunctionArgID `default:"[]"`
}) (*core.Function, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	returnType, err := args.ReturnType.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode return type: %w", err)
	}
	fnArgs, err := collectIDObjectResults(ctx, dag, args.Args)
	if err != nil {
		return nil, fmt.Errorf("failed to decode function args: %w", err)
	}
	fn := &core.Function{
		Name:         args.Name,
		OriginalName: args.Name,
		ReturnType:   returnType,
		Deprecated:   args.Deprecated,
	}
	fn = fn.WithDescription(args.Description)
	for _, arg := range fnArgs {
		fn = fn.WithArg(arg)
	}
	return fn, nil
}

func (s *moduleSchema) sourceMap(ctx context.Context, _ *core.Query, args struct {
	Module   dagql.Optional[dagql.String] `internal:"true"`
	Filename string
	Line     int
	Column   int
}) (*core.SourceMap, error) {
	var module string
	if args.Module.Valid {
		module = string(args.Module.Value)
	}
	return &core.SourceMap{
		Module:   module,
		Filename: args.Filename,
		Line:     args.Line,
		Column:   args.Column,
	}, nil
}

// sourceMapURLCacheKey keys SourceMap.url by the repository and commit its
// module is loaded from. The source map itself is the same at every commit, so
// without this key one commit's link would answer for another's. It asks
// core.SourceMapGit, as the resolver does, so that the two agree on which
// source maps have a link.
func (s *moduleSchema) sourceMapURLCacheKey(
	ctx context.Context,
	parent dagql.ObjectResult[*core.SourceMap],
	_ struct{},
	req *dagql.CallRequest,
) error {
	git, err := core.SourceMapGit(ctx, parent.Self())
	if err != nil {
		return err
	}
	var base string
	if git != nil {
		base = hashutil.HashStrings(git.HTMLRepoURL, git.Commit).String()
	}
	return req.SetImplicitInput(ctx, "sourceMapGitBase", dagql.NewString(base))
}

// sourceMapURL is the browser link to the source map's file in the git
// repository of the module that owns it, or "" if the source map points into
// no file, or if that module is not served to the caller or is not loaded from
// git.
func (s *moduleSchema) sourceMapURL(
	ctx context.Context,
	parent dagql.ObjectResult[*core.SourceMap],
	_ struct{},
) (dagql.String, error) {
	sourceMap := parent.Self()
	git, err := core.SourceMapGit(ctx, sourceMap)
	if err != nil || git == nil {
		return "", err
	}
	link, err := git.Link(sourceMap.Filename, sourceMap.Line, sourceMap.Column)
	if err != nil {
		return "", fmt.Errorf("source map link: %w", err)
	}
	return dagql.String(link), nil
}

func (s *moduleSchema) functionWithDescription(ctx context.Context, fn *core.Function, args struct {
	Description string
}) (*core.Function, error) {
	return fn.WithDescription(args.Description), nil
}

func (s *moduleSchema) functionWithDeprecated(ctx context.Context, fn *core.Function, args struct {
	Reason *string
}) (*core.Function, error) {
	return fn.WithDeprecated(args.Reason), nil
}

func (s *moduleSchema) functionWithCheck(ctx context.Context, fn *core.Function, args struct{}) (*core.Function, error) {
	return fn.WithCheck(), nil
}

func (s *moduleSchema) functionWithGenerator(ctx context.Context, fn *core.Function, args struct{}) (*core.Function, error) {
	return fn.WithGenerator(), nil
}

func (s *moduleSchema) functionAsConstructor(ctx context.Context, fn *core.Function, _ struct{}) (*core.Function, error) {
	fn = fn.Clone()
	fn.Name = ""
	fn.OriginalName = ""
	return fn, nil
}

func (s *moduleSchema) functionWithUp(ctx context.Context, fn *core.Function, args struct{}) (*core.Function, error) {
	return fn.WithUp(), nil
}

func (s *moduleSchema) functionWithAgent(ctx context.Context, fn *core.Function, args struct{}) (*core.Function, error) {
	return fn.WithAgent(), nil
}

func (s *moduleSchema) functionWithArg(ctx context.Context, fn *core.Function, args struct {
	Name           string
	TypeDef        core.TypeDefID
	Description    string    `default:""`
	DefaultValue   core.JSON `default:""`
	DefaultPath    string    `default:""`
	DefaultAddress string    `default:""`
	Ignore         []string  `default:"[]"`
	SourceMap      dagql.Optional[core.SourceMapID]
	Deprecated     *string
	// Unset unless the caller sets it, so no client sends it to an engine
	// without it.
	Batch dagql.Optional[dagql.Boolean]
}) (*core.Function, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	argType, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode arg type: %w", err)
	}
	argTypeID, err := argType.ID()
	if err != nil {
		return nil, fmt.Errorf("failed to get arg type id: %w", err)
	}
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}

	// Check if multiple default values are used, return an error if so.
	defaultSet := []bool{
		args.DefaultValue != nil,
		args.DefaultPath != "",
		args.DefaultAddress != "",
	}
	defaultCount := 0
	for _, v := range defaultSet {
		if v {
			defaultCount++
		}
	}
	if defaultCount > 1 {
		return nil, fmt.Errorf("cannot set more than one default value")
	}

	// Check if default path from context is set for supported type
	if args.DefaultPath != "" {
		if argType.Self().Kind != core.TypeDefKindObject {
			return nil, fmt.Errorf("can only set default path for Object, not %s", argType.Self().Kind)
		}
		name := argType.Self().AsObject.Value.Self().Name
		if !slices.Contains([]string{"Directory", "File", "GitRepository", "GitRef"}, name) {
			return nil, fmt.Errorf("cannot set default path for %s", name)
		}
	}

	// Check if default address is set for supported type (Container only)
	if args.DefaultAddress != "" {
		if argType.Self().Kind != core.TypeDefKindObject {
			return nil, fmt.Errorf("can only set default address for Object, not %s", argType.Self().Kind)
		}
		name := argType.Self().AsObject.Value.Self().Name
		if name != "Container" {
			return nil, fmt.Errorf("can only set default address for Container type, not %s", name)
		}
	}

	// Check if ignore is set for non-directory type
	if len(args.Ignore) > 0 {
		if argType.Self().Kind != core.TypeDefKindObject {
			return nil, fmt.Errorf("can only set ignore for Object type, not %s", argType.Self().Kind)
		}
		name := argType.Self().AsObject.Value.Self().Name
		if name != "Directory" {
			return nil, fmt.Errorf("can only set ignore for Directory type, not %s", name)
		}
	}

	// When using a default path or address, SDKs can't set a default value and the argument
	// may be non-nullable, so we need to enforce it as optional.
	var arg dagql.ObjectResult[*core.FunctionArg]
	if err := dag.Select(ctx, dag.Root(), &arg, dagql.Selector{
		Field: "__functionArg",
		View:  typeDefNamingView(ctx),
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(args.Name)},
			{Name: "typeDef", Value: dagql.NewID[*core.TypeDef](argTypeID)},
			{Name: "description", Value: dagql.String(args.Description)},
			{Name: "defaultValue", Value: args.DefaultValue},
			{Name: "defaultPath", Value: dagql.String(args.DefaultPath)},
			{Name: "defaultAddress", Value: dagql.String(args.DefaultAddress)},
			{Name: "ignore", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(args.Ignore...))},
			{Name: "sourceMap", Value: optID(sourceMap)},
			{Name: "deprecated", Value: optString(args.Deprecated)},
			{Name: "batch", Value: dagql.Boolean(args.Batch.Valid && args.Batch.Value.Bool())},
		},
	}); err != nil {
		return nil, err
	}
	return fn.WithArg(arg), nil
}

func (s *moduleSchema) functionArgBatch(_ context.Context, arg *core.FunctionArg, _ struct{}) (dagql.Boolean, error) {
	return dagql.Boolean(arg.Batch), nil
}

func (s *moduleSchema) functionWithArgResult(ctx context.Context, fn *core.Function, args struct {
	Arg core.FunctionArgID
}) (*core.Function, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	arg, err := args.Arg.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode function arg: %w", err)
	}
	return fn.WithArg(arg), nil
}

func (s *moduleSchema) functionWithReturnType(ctx context.Context, fn *core.Function, args struct {
	ReturnType core.TypeDefID
}) (*core.Function, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	returnType, err := args.ReturnType.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode return type: %w", err)
	}
	return fn.WithReturnType(returnType), nil
}

func (s *moduleSchema) functionWithSourceMap(ctx context.Context, fn *core.Function, args struct {
	SourceMap core.SourceMapID
}) (*core.Function, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	sourceMap, err := args.SourceMap.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode source map: %w", err)
	}
	return fn.WithSourceMap(sourceMap), nil
}

func (s *moduleSchema) functionWithSourceMapResult(ctx context.Context, fn *core.Function, args struct {
	SourceMap dagql.Optional[core.SourceMapID]
}) (*core.Function, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return fn.WithSourceMap(sourceMap), nil
}

func (s *moduleSchema) functionArgWithTypeDef(ctx context.Context, arg *core.FunctionArg, args struct {
	TypeDef core.TypeDefID
}) (*core.FunctionArg, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	typeDef, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode arg type: %w", err)
	}
	return arg.WithTypeDef(typeDef), nil
}

func (s *moduleSchema) functionArgWithSourceMap(ctx context.Context, arg *core.FunctionArg, args struct {
	SourceMap dagql.Optional[core.SourceMapID]
}) (*core.FunctionArg, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return arg.WithSourceMap(sourceMap), nil
}

func (s *moduleSchema) functionArgWithDefaultValue(ctx context.Context, arg *core.FunctionArg, args struct {
	DefaultValue core.JSON `default:""`
}) (*core.FunctionArg, error) {
	return arg.WithDefaultValue(args.DefaultValue), nil
}

func (s *moduleSchema) functionArgWithDefaultPath(ctx context.Context, arg *core.FunctionArg, args struct {
	DefaultPath string `default:""`
}) (*core.FunctionArg, error) {
	return arg.WithDefaultPath(args.DefaultPath), nil
}

func (s *moduleSchema) functionArgWithDefaultAddress(ctx context.Context, arg *core.FunctionArg, args struct {
	DefaultAddress string `default:""`
}) (*core.FunctionArg, error) {
	return arg.WithDefaultAddress(args.DefaultAddress), nil
}

func (s *moduleSchema) functionArgWithIgnore(ctx context.Context, arg *core.FunctionArg, args struct {
	Ignore []string `default:"[]"`
}) (*core.FunctionArg, error) {
	return arg.WithIgnore(args.Ignore), nil
}

func (s *moduleSchema) functionWithCachePolicy(
	ctx context.Context,
	fn *core.Function,
	args struct {
		Policy     core.FunctionCachePolicy
		TimeToLive dagql.Optional[dagql.String]
	},
) (*core.Function, error) {
	fn = fn.Clone()

	fn.CachePolicy = args.Policy

	if args.TimeToLive.Valid {
		// For now, restrict TTLs to the default policy. We could support it
		// for PerSession in the future if desired.
		if fn.CachePolicy != core.FunctionCachePolicyDefault {
			return nil, errors.New("time to live can only be set with default cache policy")
		}

		ttlDuration, err := time.ParseDuration(string(args.TimeToLive.Value))
		if err != nil {
			return nil, fmt.Errorf("failed to parse time to live duration %q: %w", args.TimeToLive.Value, err)
		}

		switch {
		case ttlDuration == 0:
			// a TTL of 0 sounds an awful lot like "never cache", so we treat it that way.
			fn.CachePolicy = core.FunctionCachePolicyNever

		case ttlDuration < core.MinFunctionCacheTTLSeconds*time.Second:
			return nil, fmt.Errorf("time to live duration must be at least %q, got %q",
				(core.MinFunctionCacheTTLSeconds * time.Second).String(),
				args.TimeToLive.Value,
			)

		default:
			fn.CacheTTLSeconds = dagql.NonNull(dagql.Int(int(ttlDuration.Seconds())))
		}
	}

	return fn, nil
}

func (s *moduleSchema) objectTypeDefWithField(ctx context.Context, obj *core.ObjectTypeDef, args struct {
	Field core.FieldTypeDefID
}) (*core.ObjectTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	field, err := args.Field.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode field: %w", err)
	}
	return obj.WithField(field), nil
}

func (s *moduleSchema) objectTypeDefWithName(ctx context.Context, obj *core.ObjectTypeDef, args struct {
	Name string
}) (*core.ObjectTypeDef, error) {
	return obj.WithName(args.Name), nil
}

func (s *moduleSchema) objectTypeDefWithSourceMap(ctx context.Context, obj *core.ObjectTypeDef, args struct {
	SourceMap dagql.Optional[core.SourceMapID]
}) (*core.ObjectTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return obj.WithSourceMap(sourceMap), nil
}

func (s *moduleSchema) objectTypeDefWithSourceModuleName(ctx context.Context, obj *core.ObjectTypeDef, args struct {
	SourceModuleName dagql.Optional[dagql.String]
}) (*core.ObjectTypeDef, error) {
	if !args.SourceModuleName.Valid {
		return obj.WithSourceModuleName(""), nil
	}
	return obj.WithSourceModuleName(string(args.SourceModuleName.Value)), nil
}

func (s *moduleSchema) objectTypeDefWithFunction(ctx context.Context, obj *core.ObjectTypeDef, args struct {
	Function core.FunctionID
}) (*core.ObjectTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	fn, err := args.Function.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode function: %w", err)
	}
	return obj.WithFunction(fn), nil
}

func (s *moduleSchema) objectTypeDefWithFunctions(ctx context.Context, obj *core.ObjectTypeDef, args struct {
	Functions []core.FunctionID
}) (*core.ObjectTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	fns, err := collectIDObjectResults(ctx, dag, args.Functions)
	if err != nil {
		return nil, fmt.Errorf("failed to decode functions: %w", err)
	}
	for _, fn := range fns {
		obj = obj.WithFunction(fn)
	}
	return obj, nil
}

func (s *moduleSchema) objectTypeDefWithConstructor(ctx context.Context, obj *core.ObjectTypeDef, args struct {
	Function core.FunctionID
}) (*core.ObjectTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	fn, err := args.Function.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode constructor function: %w", err)
	}
	return obj.WithConstructor(fn), nil
}

func (s *moduleSchema) interfaceTypeDefWithFunction(ctx context.Context, iface *core.InterfaceTypeDef, args struct {
	Function core.FunctionID
}) (*core.InterfaceTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	fn, err := args.Function.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode function: %w", err)
	}
	return iface.WithFunction(fn), nil
}

func (s *moduleSchema) interfaceTypeDefWithFunctions(ctx context.Context, iface *core.InterfaceTypeDef, args struct {
	Functions []core.FunctionID
}) (*core.InterfaceTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	fns, err := collectIDObjectResults(ctx, dag, args.Functions)
	if err != nil {
		return nil, fmt.Errorf("failed to decode functions: %w", err)
	}
	for _, fn := range fns {
		iface = iface.WithFunction(fn)
	}
	return iface, nil
}

func (s *moduleSchema) interfaceTypeDefWithName(ctx context.Context, iface *core.InterfaceTypeDef, args struct {
	Name string
}) (*core.InterfaceTypeDef, error) {
	return iface.WithName(args.Name), nil
}

func (s *moduleSchema) interfaceTypeDefWithSourceMap(ctx context.Context, iface *core.InterfaceTypeDef, args struct {
	SourceMap dagql.Optional[core.SourceMapID]
}) (*core.InterfaceTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return iface.WithSourceMap(sourceMap), nil
}

func (s *moduleSchema) interfaceTypeDefWithSourceModuleName(ctx context.Context, iface *core.InterfaceTypeDef, args struct {
	SourceModuleName dagql.Optional[dagql.String]
}) (*core.InterfaceTypeDef, error) {
	if !args.SourceModuleName.Valid {
		return iface.WithSourceModuleName(""), nil
	}
	return iface.WithSourceModuleName(string(args.SourceModuleName.Value)), nil
}

func (s *moduleSchema) inputTypeDefWithField(ctx context.Context, input *core.InputTypeDef, args struct {
	Field core.FieldTypeDefID
}) (*core.InputTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	field, err := args.Field.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode field: %w", err)
	}
	return input.WithField(field), nil
}

func (s *moduleSchema) fieldTypeDefWithTypeDef(ctx context.Context, field *core.FieldTypeDef, args struct {
	TypeDef core.TypeDefID
}) (*core.FieldTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	typeDef, err := args.TypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode field type: %w", err)
	}
	return field.WithTypeDef(typeDef), nil
}

func (s *moduleSchema) fieldTypeDefWithSourceMap(ctx context.Context, field *core.FieldTypeDef, args struct {
	SourceMap dagql.Optional[core.SourceMapID]
}) (*core.FieldTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return field.WithSourceMap(sourceMap), nil
}

func (s *moduleSchema) listTypeDefWithElementTypeDef(ctx context.Context, list *core.ListTypeDef, args struct {
	ElementTypeDef core.TypeDefID
}) (*core.ListTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	elementTypeDef, err := args.ElementTypeDef.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode element type: %w", err)
	}
	return list.WithElementTypeDef(elementTypeDef), nil
}

func (s *moduleSchema) enumTypeDefWithMember(ctx context.Context, enum *core.EnumTypeDef, args struct {
	Member core.EnumMemberTypeDefID
}) (*core.EnumTypeDef, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	member, err := args.Member.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to decode member: %w", err)
	}
	return enum.WithMember(member)
}

func (s *moduleSchema) enumTypeDefWithName(ctx context.Context, enum *core.EnumTypeDef, args struct {
	Name string
}) (*core.EnumTypeDef, error) {
	return enum.WithName(args.Name), nil
}

func (s *moduleSchema) scalarTypeDefWithName(ctx context.Context, scalar *core.ScalarTypeDef, args struct {
	Name string
}) (*core.ScalarTypeDef, error) {
	return scalar.WithName(args.Name), nil
}

func (s *moduleSchema) enumTypeDefWithSourceMap(ctx context.Context, enum *core.EnumTypeDef, args struct {
	SourceMap dagql.Optional[core.SourceMapID]
}) (*core.EnumTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return enum.WithSourceMap(sourceMap), nil
}

func (s *moduleSchema) enumTypeDefWithSourceModuleName(ctx context.Context, enum *core.EnumTypeDef, args struct {
	SourceModuleName dagql.Optional[dagql.String]
}) (*core.EnumTypeDef, error) {
	if !args.SourceModuleName.Valid {
		return enum.WithSourceModuleName(""), nil
	}
	return enum.WithSourceModuleName(string(args.SourceModuleName.Value)), nil
}

func (s *moduleSchema) enumMemberTypeDefWithName(ctx context.Context, member *core.EnumMemberTypeDef, args struct {
	Name string
}) (*core.EnumMemberTypeDef, error) {
	return member.WithName(args.Name), nil
}

func (s *moduleSchema) enumMemberTypeDefWithSourceMap(ctx context.Context, member *core.EnumMemberTypeDef, args struct {
	SourceMap dagql.Optional[core.SourceMapID]
}) (*core.EnumMemberTypeDef, error) {
	sourceMap, err := s.loadSourceMapResult(ctx, args.SourceMap)
	if err != nil {
		return nil, err
	}
	return member.WithSourceMap(sourceMap), nil
}

type currentModuleArgs struct {
	ImplementationScopedMod dagql.Optional[core.ModuleID] `internal:"true"`
}

func (s *moduleSchema) currentModuleCacheKey(
	ctx context.Context,
	parent dagql.ObjectResult[*core.Query],
	args currentModuleArgs,
	req *dagql.CallRequest,
) error {
	if args.ImplementationScopedMod.Valid {
		return nil
	}

	mod, err := parent.Self().CurrentModule(ctx)
	if err != nil {
		return fmt.Errorf("failed to get current module: %w", err)
	}
	scopedMod, err := core.ImplementationScopedModule(ctx, mod)
	if err != nil {
		return fmt.Errorf("failed to get implementation-scoped current module: %w", err)
	}
	scopedModID, err := scopedMod.ID()
	if err != nil {
		return fmt.Errorf("failed to get implementation-scoped current module ID: %w", err)
	}
	args.ImplementationScopedMod = dagql.Opt(dagql.NewID[*core.Module](scopedModID))
	return req.SetArgInput(ctx, "implementationScopedMod", dagql.NewID[*core.Module](scopedModID), false)
}

func (s *moduleSchema) currentModule(
	ctx context.Context,
	self *core.Query,
	args currentModuleArgs,
) (*core.CurrentModule, error) {
	if !args.ImplementationScopedMod.Valid {
		return nil, errors.New("missing source module argument")
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	mod, err := args.ImplementationScopedMod.Value.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to load implementation-scoped module: %w", err)
	}
	return &core.CurrentModule{Module: mod}, nil
}

func (s *moduleSchema) currentFunctionCall(ctx context.Context, self *core.Query, _ struct{}) (*core.FunctionCall, error) {
	fnCall, err := self.CurrentFunctionCall(ctx)
	if err != nil {
		return nil, err
	}
	// The result is cached for the session, so it is a view that holds nothing
	// of the run that serves the call.
	return fnCall.APIView(), nil
}

// nodeInterfaceType is a dagql.Typed marker naming the universal Node interface,
// used as currentNode's return type so the field resolves to Node!.
type nodeInterfaceType struct{}

func (nodeInterfaceType) Type() *ast.Type {
	return &ast.Type{NamedType: "Node", NonNull: true}
}

func (s *moduleSchema) moduleRuntime(ctx context.Context, mod *core.Module, _ struct{}) (dagql.Nullable[dagql.ObjectResult[*core.Container]], error) {
	if mod.Runtime.Valid {
		return mod.Runtime, nil
	}

	runtime, err := mod.LoadRuntime(ctx)
	if err != nil {
		return dagql.Nullable[dagql.ObjectResult[*core.Container]]{}, err
	}
	if ctr, ok := runtime.AsContainer(); ok {
		return dagql.NonNull(ctr), nil
	}
	return dagql.Nullable[dagql.ObjectResult[*core.Container]]{}, nil
}

func (s *moduleSchema) moduleServe(ctx context.Context, modMeta dagql.ObjectResult[*core.Module], args struct {
	IncludeDependencies dagql.Optional[dagql.Boolean]
	Main                dagql.Optional[dagql.Boolean]
	Entrypoint          dagql.Optional[dagql.Boolean]
}) (dagql.Nullable[core.Void], error) {
	void := dagql.Null[core.Void]()

	// What the module does once served is decided by files beside the module
	// that serves it, which no key of the work counts (markReadsModuleTree).
	markReadsModuleTree(ctx)

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return void, err
	}

	includeDependencies := args.IncludeDependencies.Valid && args.IncludeDependencies.Value.Bool()
	if args.Main.Valid && args.Entrypoint.Valid {
		return void, fmt.Errorf("cannot set both main and deprecated entrypoint")
	}
	main := args.Main.Valid && args.Main.Value.Bool()
	if args.Entrypoint.Valid {
		main = args.Entrypoint.Value.Bool()
	}
	return void, query.ServeModule(ctx, modMeta, includeDependencies, main)
}

type serveModuleArgs struct {
	Address string
	RefPin  string `default:""`
}

// serveModule resolves an address to a module and serves it, namespaced, in the
// calling session.
//
// It exists so a client generated *into a module* can bootstrap the module it is
// bound to. Such a client cannot spell the local half of that itself: the
// workspace APIs are deliberately absent from a module's schema
// (core.FieldsToIgnoreForModuleIntrospection), so resolving a workspace path
// would mean falling back to a raw GraphQL query. Address resolution happens
// engine-side instead, leaving one call that is legitimate from a module.
func (s *moduleSchema) serveModule(ctx context.Context, self *core.Query, args serveModuleArgs) (dagql.Nullable[core.Void], error) {
	void := dagql.Null[core.Void]()

	markReadsModuleTree(ctx)

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return void, err
	}

	kind, ok := moduleAddressKind(args.Address)
	if !ok {
		return void, fmt.Errorf("serve module %q: use a module address or an explicit workspace path such as %q; installed module names are not accepted", args.Address, "./"+args.Address)
	}

	// A call that a plan made again at another commit can make again is one
	// that serves a module of the tree the caller is a commit of: it finds the
	// module in that commit's own tree. Any other call reads what no plan can
	// check (reportServe).
	replayable := false
	var src dagql.ObjectResult[*core.ModuleSource]
	if kind == core.ModuleSourceKindGit {
		sel := gitClientModuleSourceSelector(args.Address, args.RefPin)
		caller, callerErr := self.Server.ModuleParent(ctx)
		if callerErr != nil && !errors.Is(callerErr, core.ErrNoCurrentModule) {
			return void, fmt.Errorf("serve module %q: %w", args.Address, callerErr)
		}
		resolveCtx, declared := ctx, false
		if callerErr == nil {
			if declared, err = callerDeclaresGitClient(ctx, dag, caller, args.Address); err != nil {
				return void, fmt.Errorf("serve module %q from module %q: %w", args.Address, caller.Self().Name(), err)
			}
			if declared {
				// The module's own config declares this client, as a module's
				// config declares a dependency: resolve it with the credentials
				// dependency resolution may use.
				resolveCtx = core.WithModuleDependencyResolution(ctx)
			}
		}
		if err := dag.Select(resolveCtx, dag.Root(), &src, sel); err != nil {
			if callerErr == nil && !declared && errors.Is(err, gitutil.ErrGitAuthFailed) {
				return void, fmt.Errorf("serve module %q: %w; declare it as a client of module %q's scope", args.Address, err, caller.Self().Name())
			}
			return void, fmt.Errorf("serve module %q: %w", args.Address, err)
		}
		if declared {
			// The source may have been fetched with the credentials the
			// session lent, which the key of the function call this serves
			// doesn't name: its result requires them.
			fnCall, err := self.Server.EnclosingFunctionCall(ctx)
			if err != nil && !errors.Is(err, core.ErrNoCurrentFunctionCall) {
				return void, fmt.Errorf("serve module %q from module %q: %w", args.Address, caller.Self().Name(), err)
			}
			fnCall.BorrowSessionResourcesOf(src)
		}
	} else if caller, err := self.Server.ModuleParent(ctx); err == nil {
		// A module's code may run in a process the engine does not treat as the
		// module, such as one its entrypoint starts; the nearest ancestor that
		// is a module is the one whose tree the address names.
		replayable = callerTreeIsACommit(caller)
		if src, err = callerTreeModuleSource(ctx, dag, caller, args.Address); err != nil {
			return void, fmt.Errorf("serve module %q from module %q: %w", args.Address, caller.Self().Name(), err)
		}
	} else if !errors.Is(err, core.ErrNoCurrentModule) {
		return void, fmt.Errorf("serve module %q: %w", args.Address, err)
	} else {
		// currentWorkspace prefers a Workspace bound into the context (a
		// generator/check group, or an agent's overlaid workspace) over the
		// session's, so the address resolves against the tree the caller works in.
		var ws dagql.ObjectResult[*core.Workspace]
		if err := dag.Select(ctx, dag.Root(), &ws, dagql.Selector{Field: "currentWorkspace"}); err != nil {
			return void, fmt.Errorf("serve module %q: %w", args.Address, err)
		}
		if err := dag.Select(ctx, ws, &src, dagql.Selector{
			Field: "moduleSource",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String(args.Address)}},
		}); err != nil {
			return void, fmt.Errorf("serve module %q: %w", args.Address, err)
		}
	}

	var mod dagql.ObjectResult[*core.Module]
	if err := dag.Select(ctx, src, &mod, dagql.Selector{Field: "asModule"}); err != nil {
		return void, fmt.Errorf("serve module %q: %w", args.Address, err)
	}
	if err := self.ServeModule(ctx, mod, false, false); err != nil {
		return void, err
	}
	reportServe(ctx, mod, replayable)
	return void, nil
}

// markReadsModuleTree says that the work of the call under ctx reads the tree
// that its module is loaded from, beside the module's own files: it serves a
// module of that tree, or reads the module's Git ref, whose tree is the commit's.
// The module's own files, and so its digest, don't hold what lies beside them,
// and a record of what the work read of its observed directories says nothing of
// it (dagql.MarkReadsContext): no record of such a run answers a run at another
// commit, where what lies beside the module may be other.
func markReadsModuleTree(ctx context.Context) {
	dagql.MarkReadsContext(ctx)
}

// reportServe says what a call of serveModule did, for the plan of the function
// that made it (dagql.ReadMetadata.ClientEffect): the static implementation of
// the module it served, which is decided by what the call read of the commit, so
// that a plan made again at another commit is answered only where it serves the
// same module. A call that no plan can make again marks what it read instead.
func reportServe(ctx context.Context, mod dagql.ObjectResult[*core.Module], replayable bool) {
	if !replayable {
		dagql.MarkUncheckableRead(ctx)
		return
	}
	if !dagql.WantsReadAnswer(ctx) {
		return
	}
	static, err := mod.Self().StaticImplementationDigest(dagql.WithoutReadState(ctx))
	if err != nil {
		// the call is made all the same: its function has no record
		slog.Warn("a call that serves a module reports no answer to the plan of its function", "module", mod.Self().Name(), "err", err)
		return
	}
	dagql.NoteReadAnswer(ctx, hashutil.HashStrings("Query.serveModule", static.String()).String())
}

// gitClientModuleSourceSelector selects the module source that a generated
// client for the git module address, pinned to refPin, is served.
func gitClientModuleSourceSelector(address, refPin string) dagql.Selector {
	sel := workspaceClientModuleSourceSelector(address)
	if refPin != "" {
		sel.Args = append(sel.Args, dagql.NamedInput{Name: "refPin", Value: dagql.String(refPin)})
	}
	if gitutil.IsCommitSHA(refPin) {
		sel.Args = append(sel.Args, dagql.NamedInput{Name: "pinOverridesVersion", Value: dagql.Boolean(true)})
	}
	return sel
}

type currentTypeDefsArgs struct {
	ReturnAllTypes bool `default:"false"`
	HideCore       dagql.Optional[dagql.Boolean]
}

func (s *moduleSchema) currentTypeDefs(ctx context.Context, self *core.Query, args currentTypeDefsArgs) (dagql.ObjectResultArray[*core.TypeDef], error) {
	deps, err := self.CurrentServedDeps(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get current module: %w", err)
	}
	dag, err := deps.Schema(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get current schema: %w", err)
	}
	typeDefs, err := deps.TypeDefs(ctx, dag)
	if err != nil {
		return nil, err
	}

	queryTypeDef, err := currentQueryTypeDef(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to load live query typedef: %w", err)
	}
	queryReplaced := false
	for i, typeDef := range typeDefs {
		if typeDef.Self() == nil || typeDef.Self().Kind != core.TypeDefKindObject {
			continue
		}
		if !typeDef.Self().AsObject.Valid || typeDef.Self().AsObject.Value.Self() == nil {
			continue
		}
		if typeDef.Self().AsObject.Value.Self().Name != "Query" {
			continue
		}
		typeDefs[i] = queryTypeDef
		queryReplaced = true
		break
	}
	if !queryReplaced {
		typeDefs = append(typeDefs, queryTypeDef)
	}

	if args.HideCore.GetOr(dagql.NewBoolean(false)).Bool() {
		typeDefs, err = stripCoreQueryFunctions(ctx, dag, typeDefs)
		if err != nil {
			return nil, err
		}
	}
	if !args.ReturnAllTypes {
		return typeDefs, nil
	}
	return expandTypeDefClosure(ctx, dag, typeDefs)
}

func stripCoreQueryFunctions(
	ctx context.Context,
	dag *dagql.Server,
	typeDefs dagql.ObjectResultArray[*core.TypeDef],
) (dagql.ObjectResultArray[*core.TypeDef], error) {
	result := make(dagql.ObjectResultArray[*core.TypeDef], 0, len(typeDefs))
	for _, typeDef := range typeDefs {
		typeDefSelf := typeDef.Self()
		if typeDefSelf == nil || typeDefSelf.Kind != core.TypeDefKindObject || !typeDefSelf.AsObject.Valid || typeDefSelf.AsObject.Value.Self() == nil || typeDefSelf.AsObject.Value.Self().Name != "Query" {
			result = append(result, typeDef)
			continue
		}

		queryObj := typeDefSelf.AsObject.Value
		queryObjSelf := queryObj.Self()

		var sourceMap dagql.ObjectResult[*core.SourceMap]
		if queryObjSelf.SourceMap.Valid {
			sourceMap = queryObjSelf.SourceMap.Value
		}

		var filteredObj dagql.ObjectResult[*core.ObjectTypeDef]
		if err := dag.Select(ctx, dag.Root(), &filteredObj, dagql.Selector{
			Field: "__objectTypeDef",
			Args: []dagql.NamedInput{
				{Name: "name", Value: dagql.String(queryObjSelf.Name)},
				{Name: "description", Value: dagql.String(queryObjSelf.Description)},
				{Name: "sourceMap", Value: optID(sourceMap)},
				{Name: "deprecated", Value: optString(queryObjSelf.Deprecated)},
				{Name: "sourceModuleName", Value: core.OptSourceModuleName(queryObjSelf.SourceModuleName)},
			},
		}); err != nil {
			return nil, fmt.Errorf("create filtered Query object typedef: %w", err)
		}

		for _, field := range queryObjSelf.Fields {
			if field.Self() == nil {
				continue
			}
			fieldID, err := core.ResultIDInput(field)
			if err != nil {
				return nil, err
			}
			if err := dag.Select(ctx, filteredObj, &filteredObj, dagql.Selector{
				Field: "__withField",
				Args:  []dagql.NamedInput{{Name: "field", Value: fieldID}},
			}); err != nil {
				return nil, fmt.Errorf("add Query field %q to filtered typedef: %w", field.Self().Name, err)
			}
		}

		for _, fn := range queryObjSelf.Functions {
			if fn.Self() == nil {
				continue
			}
			if fn.Self().SourceModuleName == "" && fn.Self().Name != "with" {
				continue
			}
			fnID, err := core.ResultIDInput(fn)
			if err != nil {
				return nil, err
			}
			if err := dag.Select(ctx, filteredObj, &filteredObj, dagql.Selector{
				Field: "__withFunction",
				Args:  []dagql.NamedInput{{Name: "function", Value: fnID}},
			}); err != nil {
				return nil, fmt.Errorf("add Query function %q to filtered typedef: %w", fn.Self().Name, err)
			}
		}

		objID, err := core.ResultIDInput(filteredObj)
		if err != nil {
			return nil, err
		}
		filteredTypeDef, err := core.SelectTypeDefWithServer(ctx, dag, dagql.Selector{
			Field: "__withObjectTypeDef",
			Args:  []dagql.NamedInput{{Name: "objectTypeDef", Value: objID}},
		})
		if err != nil {
			return nil, fmt.Errorf("wrap filtered Query typedef: %w", err)
		}

		result = append(result, filteredTypeDef)
	}
	return result, nil
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func expandTypeDefClosure(
	ctx context.Context,
	dag *dagql.Server,
	typeDefs dagql.ObjectResultArray[*core.TypeDef],
) (dagql.ObjectResultArray[*core.TypeDef], error) {
	orderedNames := make([]string, 0, len(typeDefs))
	canonicalByName := make(map[string]dagql.ObjectResult[*core.TypeDef], len(typeDefs))
	queue := make([]dagql.ObjectResult[*core.TypeDef], 0, len(typeDefs))

	enqueue := func(typeDef dagql.ObjectResult[*core.TypeDef]) error {
		if typeDef.Self() == nil {
			return nil
		}
		typeDef, err := normalizeReturnAllTypesTypeDef(ctx, dag, typeDef)
		if err != nil {
			return err
		}
		typeDefSelf := typeDef.Self()
		if typeDefSelf == nil {
			return nil
		}
		if typeDefSelf.Name == "" {
			return fmt.Errorf("typedef %q missing canonical name", typeDefSelf.Kind)
		}

		if existing, found := canonicalByName[typeDefSelf.Name]; !found {
			orderedNames = append(orderedNames, typeDefSelf.Name)
			canonicalByName[typeDefSelf.Name] = typeDef
			queue = append(queue, typeDef)
		} else if typeDefIsStub(existing.Self()) && !typeDefIsStub(typeDefSelf) {
			canonicalByName[typeDefSelf.Name] = typeDef
			queue = append(queue, typeDef)
		}
		return nil
	}

	for _, typeDef := range typeDefs {
		if err := enqueue(typeDef); err != nil {
			return nil, err
		}
	}

	for len(queue) > 0 {
		typeDef := queue[0]
		queue = queue[1:]
		typeDefSelf := typeDef.Self()
		if typeDefSelf == nil {
			continue
		}

		switch typeDefSelf.Kind {
		case core.TypeDefKindList:
			if typeDefSelf.AsList.Valid && typeDefSelf.AsList.Value.Self() != nil {
				if err := enqueue(typeDefSelf.AsList.Value.Self().ElementTypeDef); err != nil {
					return nil, err
				}
			}
		case core.TypeDefKindObject:
			if !typeDefSelf.AsObject.Valid || typeDefSelf.AsObject.Value.Self() == nil {
				continue
			}
			objs, err := objectsToExpand(ctx, dag, typeDefSelf.AsObject.Value)
			if err != nil {
				return nil, err
			}
			for _, obj := range objs {
				for _, field := range obj.Fields {
					if field.Self() == nil {
						continue
					}
					if err := enqueue(field.Self().TypeDef); err != nil {
						return nil, err
					}
				}
				for _, fn := range obj.Functions {
					if fn.Self() == nil {
						continue
					}
					if err := enqueue(fn.Self().ReturnType); err != nil {
						return nil, err
					}
					for _, arg := range fn.Self().Args {
						if arg.Self() == nil {
							continue
						}
						if err := enqueue(arg.Self().TypeDef); err != nil {
							return nil, err
						}
					}
				}
				if obj.Constructor.Valid && obj.Constructor.Value.Self() != nil {
					if err := enqueue(obj.Constructor.Value.Self().ReturnType); err != nil {
						return nil, err
					}
					for _, arg := range obj.Constructor.Value.Self().Args {
						if arg.Self() == nil {
							continue
						}
						if err := enqueue(arg.Self().TypeDef); err != nil {
							return nil, err
						}
					}
				}
			}
		case core.TypeDefKindInterface:
			if !typeDefSelf.AsInterface.Valid || typeDefSelf.AsInterface.Value.Self() == nil {
				continue
			}
			iface := typeDefSelf.AsInterface.Value.Self()
			for _, fn := range iface.Functions {
				if fn.Self() == nil {
					continue
				}
				if err := enqueue(fn.Self().ReturnType); err != nil {
					return nil, err
				}
				for _, arg := range fn.Self().Args {
					if arg.Self() == nil {
						continue
					}
					if err := enqueue(arg.Self().TypeDef); err != nil {
						return nil, err
					}
				}
			}
		case core.TypeDefKindInput:
			if !typeDefSelf.AsInput.Valid || typeDefSelf.AsInput.Value.Self() == nil {
				continue
			}
			input := typeDefSelf.AsInput.Value.Self()
			for _, field := range input.Fields {
				if field.Self() == nil {
					continue
				}
				if err := enqueue(field.Self().TypeDef); err != nil {
					return nil, err
				}
			}
		}
	}

	ordered := make(dagql.ObjectResultArray[*core.TypeDef], 0, len(orderedNames))
	for _, name := range orderedNames {
		ordered = append(ordered, canonicalByName[name])
	}
	return ordered, nil
}

// objectsToExpand returns every shape of an object the closure has to cover.
//
// For a collection that is two: the author definition and its projection.
// TypeDef.asObject projects a collection on read, so what a consumer walks is
// the projection — and the synthesized list field carries an element type no
// author member mentions, which would otherwise be missing from the closure.
// The author definition stays in because the projection hides the author's own
// functions, whose types a consumer still reaches through the batch type.
func objectsToExpand(
	ctx context.Context,
	dag *dagql.Server,
	obj dagql.ObjectResult[*core.ObjectTypeDef],
) ([]*core.ObjectTypeDef, error) {
	self := obj.Self()
	objs := []*core.ObjectTypeDef{self}
	if self.Collection == nil || !self.Collection.Enabled {
		return objs, nil
	}
	projected, err := core.CollectionPublicObject(ctx, dag, obj)
	if err != nil {
		return nil, fmt.Errorf("project collection %q for type closure: %w", self.Name, err)
	}
	return append(objs, projected), nil
}

func normalizeReturnAllTypesTypeDef(
	ctx context.Context,
	dag *dagql.Server,
	typeDef dagql.ObjectResult[*core.TypeDef],
) (dagql.ObjectResult[*core.TypeDef], error) {
	if typeDef.Self() == nil || !typeDef.Self().Optional {
		return typeDef, nil
	}
	if err := dag.Select(ctx, typeDef, &typeDef, dagql.Selector{
		Field: "withOptional",
		Args:  []dagql.NamedInput{{Name: "optional", Value: dagql.Boolean(false)}},
	}); err != nil {
		return typeDef, fmt.Errorf("normalize typedef optional=false: %w", err)
	}
	return typeDef, nil
}

func typeDefIsStub(typeDef *core.TypeDef) bool {
	if typeDef == nil {
		return false
	}
	switch typeDef.Kind {
	case core.TypeDefKindObject:
		if !typeDef.AsObject.Valid || typeDef.AsObject.Value.Self() == nil {
			return true
		}
		obj := typeDef.AsObject.Value.Self()
		return len(obj.Fields) == 0 && len(obj.Functions) == 0 && !obj.Constructor.Valid
	case core.TypeDefKindInterface:
		if !typeDef.AsInterface.Valid || typeDef.AsInterface.Value.Self() == nil {
			return true
		}
		return len(typeDef.AsInterface.Value.Self().Functions) == 0
	case core.TypeDefKindInput:
		if !typeDef.AsInput.Valid || typeDef.AsInput.Value.Self() == nil {
			return true
		}
		return len(typeDef.AsInput.Value.Self().Fields) == 0
	case core.TypeDefKindEnum:
		if !typeDef.AsEnum.Valid || typeDef.AsEnum.Value.Self() == nil {
			return true
		}
		return len(typeDef.AsEnum.Value.Self().Members) == 0
	default:
		return false
	}
}

//nolint:gocyclo // intrinsically long state machine; refactoring would hurt clarity
func currentQueryTypeDef(ctx context.Context, dag *dagql.Server) (dagql.ObjectResult[*core.TypeDef], error) {
	dagqlSchema := dagqlintrospection.WrapSchema(dag.Schema())
	queryType := dagqlSchema.QueryType()
	codeGenType, err := core.DagqlToCodegenType(queryType)
	if err != nil {
		return dagql.ObjectResult[*core.TypeDef]{}, err
	}
	queryObjType := dag.Root().ObjectType()

	var obj dagql.ObjectResult[*core.ObjectTypeDef]
	if err := dag.Select(ctx, dag.Root(), &obj, dagql.Selector{
		Field: "__objectTypeDef",
		Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(codeGenType.Name)},
			{Name: "description", Value: dagql.String(codeGenType.Description)},
		},
	}); err != nil {
		return dagql.ObjectResult[*core.TypeDef]{}, err
	}

	for _, introspectionField := range codeGenType.Fields {
		rtType, ok, err := introspectionRefToTypeDef(ctx, dag, introspectionField.TypeRef, false)
		if err != nil {
			return dagql.ObjectResult[*core.TypeDef]{}, fmt.Errorf("failed to convert return type: %w", err)
		}
		if !ok {
			continue
		}
		rtTypeID, err := core.ResultIDInput(rtType)
		if err != nil {
			return dagql.ObjectResult[*core.TypeDef]{}, err
		}
		var sourceModuleName dagql.Optional[dagql.String]
		if fieldSpec, ok := queryObjType.FieldSpec(introspectionField.Name, dag.View); ok {
			// Module fields carry static module provenance; core fields carry
			// none. The result reference is only supplied per call.
			if fieldSpec.Module != nil {
				sourceModuleName = core.OptSourceModuleName(fieldSpec.Module.Name)
			}
		}
		var fn dagql.ObjectResult[*core.Function]
		if err := dag.Select(ctx, dag.Root(), &fn, dagql.Selector{
			Field: "__function",
			Args: []dagql.NamedInput{
				{Name: "name", Value: dagql.String(introspectionField.Name)},
				{Name: "returnType", Value: rtTypeID},
				{Name: "sourceModuleName", Value: sourceModuleName},
			},
		}); err != nil {
			return dagql.ObjectResult[*core.TypeDef]{}, err
		}
		if introspectionField.Description != "" {
			if err := dag.Select(ctx, fn, &fn, dagql.Selector{
				Field: "withDescription",
				Args:  []dagql.NamedInput{{Name: "description", Value: dagql.String(introspectionField.Description)}},
			}); err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, err
			}
		}
		if introspectionField.DeprecationReason != nil {
			if err := dag.Select(ctx, fn, &fn, dagql.Selector{
				Field: "withDeprecated",
				Args:  []dagql.NamedInput{{Name: "reason", Value: core.OptString(introspectionField.DeprecationReason)}},
			}); err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, err
			}
		}

		for _, introspectionArg := range introspectionField.Args {
			argType, ok, err := resolveArgTypeDef(ctx, dag, introspectionArg)
			if err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, fmt.Errorf("failed to convert argument type for %s.%s(%s): %w", codeGenType.Name, introspectionField.Name, introspectionArg.Name, err)
			}
			if !ok {
				continue
			}
			argTypeID, err := core.ResultIDInput(argType)
			if err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, err
			}
			var (
				defaultPath    string
				defaultAddress string
				ignore         []string
				batch          bool
				resolvedSpec   dagql.InputSpec
			)
			if fieldSpec, ok := queryObjType.FieldSpec(introspectionField.Name, dag.View); ok {
				if argSpec, ok := fieldSpec.Args.Input(introspectionArg.Name, dag.View); ok {
					resolvedSpec = argSpec
					for _, directive := range argSpec.Directives {
						switch directive.Name {
						case "batch":
							batch = true
						case "defaultPath":
							if arg := directive.Arguments.ForName("path"); arg != nil && arg.Value != nil {
								defaultPath = arg.Value.Raw
							}
						case "defaultAddress":
							if arg := directive.Arguments.ForName("address"); arg != nil && arg.Value != nil {
								defaultAddress = arg.Value.Raw
							}
						case "ignorePatterns":
							if arg := directive.Arguments.ForName("patterns"); arg != nil && arg.Value != nil && arg.Value.Kind == ast.ListValue {
								for _, child := range arg.Value.Children {
									if child != nil && child.Value != nil {
										ignore = append(ignore, child.Value.Raw)
									}
								}
							}
						}
					}
				}
			}
			defaultValue, err := introspectionDefaultToJSON(introspectionArg.DefaultValue, resolvedSpec)
			if err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, fmt.Errorf("convert default value for arg %q: %w", introspectionArg.Name, err)
			}
			var fnArg dagql.ObjectResult[*core.FunctionArg]
			if err := dag.Select(ctx, dag.Root(), &fnArg, dagql.Selector{
				Field: "__functionArgExact",
				Args: []dagql.NamedInput{
					{Name: "name", Value: dagql.String(introspectionArg.Name)},
					{Name: "typeDef", Value: argTypeID},
					{Name: "description", Value: dagql.String(introspectionArg.Description)},
					{Name: "defaultValue", Value: defaultValue},
					{Name: "defaultPath", Value: dagql.String(defaultPath)},
					{Name: "defaultAddress", Value: dagql.String(defaultAddress)},
					{Name: "ignore", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(ignore...))},
					{Name: "deprecated", Value: core.OptString(introspectionArg.DeprecationReason)},
					{Name: "batch", Value: dagql.Boolean(batch)},
				},
			}); err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, err
			}
			fnArgID, err := core.ResultIDInput(fnArg)
			if err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, err
			}
			if err := dag.Select(ctx, fn, &fn, dagql.Selector{
				Field: "__withArg",
				Args:  []dagql.NamedInput{{Name: "arg", Value: fnArgID}},
			}); err != nil {
				return dagql.ObjectResult[*core.TypeDef]{}, err
			}
		}

		fnID, err := core.ResultIDInput(fn)
		if err != nil {
			return dagql.ObjectResult[*core.TypeDef]{}, err
		}
		if err := dag.Select(ctx, obj, &obj, dagql.Selector{
			Field: "__withFunction",
			Args:  []dagql.NamedInput{{Name: "function", Value: fnID}},
		}); err != nil {
			return dagql.ObjectResult[*core.TypeDef]{}, err
		}
	}

	objID, err := core.ResultIDInput(obj)
	if err != nil {
		return dagql.ObjectResult[*core.TypeDef]{}, err
	}
	return core.SelectTypeDefWithServer(ctx, dag, dagql.Selector{
		Field: "__withObjectTypeDef",
		Args:  []dagql.NamedInput{{Name: "objectTypeDef", Value: objID}},
	})
}

func (s *moduleSchema) functionCallReturnValue(ctx context.Context, fnCall *core.FunctionCall, args struct {
	Value core.JSON
},
) (dagql.Nullable[core.Void], error) {
	// TODO: error out if caller is not coming from a module
	return dagql.Null[core.Void](), fnCall.ReturnValue(ctx, args.Value)
}

func (s *moduleSchema) functionCallReturnError(ctx context.Context, fnCall *core.FunctionCall, args struct {
	Error dagql.ID[*core.Error]
},
) (dagql.Nullable[core.Void], error) {
	// TODO: error out if caller is not coming from a module
	return dagql.Null[core.Void](), fnCall.ReturnError(ctx, args.Error)
}

func (s *moduleSchema) moduleGeneratedContextDirectory(
	ctx context.Context,
	mod dagql.ObjectResult[*core.Module],
	args struct{},
) (inst dagql.Result[*core.Directory], err error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	err = dag.Select(ctx, mod.Self().Source.Value, &inst,
		dagql.Selector{
			Field: "generatedContextDirectory",
		},
	)
	return inst, err
}

// moduleUserDefaults is the module's user defaults, as the calling session
// read them. Its result is bound to that session, as the source's are
// (moduleSourceUserDefaults).
func (s *moduleSchema) moduleUserDefaults(ctx context.Context, mod *core.Module, _ struct{}) (*core.EnvFile, error) {
	dagql.BindToSession(ctx)
	return mod.UserDefaults(ctx)
}

func (s *moduleSchema) moduleIntrospectionSchemaJSON(
	ctx context.Context,
	mod *core.Module,
	args struct{},
) (dagql.Result[*core.File], error) {
	return mod.Deps.SchemaIntrospectionJSONFileForCodegen(ctx)
}

func (s *moduleSchema) moduleDependencies(
	ctx context.Context,
	mod *core.Module,
	args struct{},
) (dagql.ObjectResultArray[*core.Module], error) {
	return moduleDependencyResults(mod.Deps)
}

// moduleDependencyResults returns the dependencies' own results, not their
// values: publishing a dependency's value again as a new result would attach
// it a second time, and a module that includes itself in its deps (always the
// case for Dang modules) would then name that new result, owned only by the
// calling session, as its self dependency.
func moduleDependencyResults(deps *core.SchemaBuilder) (dagql.ObjectResultArray[*core.Module], error) {
	depMods := make(dagql.ObjectResultArray[*core.Module], 0, len(deps.Mods()))
	for _, dep := range deps.Mods() {
		if depInst := dep.ModuleResult(); depInst.Self() != nil {
			depMods = append(depMods, depInst)
			continue
		}
		switch dep.(type) {
		case *CoreMod:
			// skip
		default:
			return nil, fmt.Errorf("unexpected mod dependency type %T", dep)
		}
	}
	return depMods, nil
}

func (s *moduleSchema) moduleWithDescription(ctx context.Context, mod *core.Module, args struct {
	Description string
}) (*core.Module, error) {
	return mod.WithDescription(args.Description), nil
}

func (s *moduleSchema) moduleWithObject(ctx context.Context, mod *core.Module, args struct {
	Object core.TypeDefID
}) (_ *core.Module, rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	def, err := args.Object.Load(ctx, dag)
	if err != nil {
		return nil, err
	}
	return core.EnvHook{Server: dag}.ModuleWithObject(ctx, mod, def)
}

func (s *moduleSchema) moduleWithInterface(ctx context.Context, mod *core.Module, args struct {
	Iface core.TypeDefID
}) (_ *core.Module, rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	def, err := args.Iface.Load(ctx, dag)
	if err != nil {
		return nil, err
	}
	return mod.WithInterface(ctx, def)
}

func (s *moduleSchema) moduleWithEnum(ctx context.Context, mod *core.Module, args struct {
	Enum core.TypeDefID
}) (_ *core.Module, rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	def, err := args.Enum.Load(ctx, dag)
	if err != nil {
		return nil, err
	}

	return mod.WithEnum(ctx, def)
}

func (s *moduleSchema) currentModuleName(
	ctx context.Context,
	curMod *core.CurrentModule,
	args struct{},
) (string, error) {
	return curMod.Module.Self().NameField, nil
}

// currentModuleNamingArgs are the naming identity of the module CurrentModule
// stands for, filled in by currentModuleNamingCacheKey. CurrentModule itself
// is implementation-scoped: two loads of one module under different names
// (dependency aliases) share it, so its own source may carry the other's name.
type currentModuleNamingArgs struct {
	ModuleSource dagql.Optional[core.ModuleSourceID] `internal:"true"`
}

// currentModuleNamingCacheKey records the source of the module the caller
// actually runs as, so CurrentModule.naming and gitRef answer, and are cached,
// for that load rather than whichever load the implementation-scoped
// CurrentModule came from.
func (s *moduleSchema) currentModuleNamingCacheKey(
	ctx context.Context,
	_ dagql.ObjectResult[*core.CurrentModule],
	args currentModuleNamingArgs,
	req *dagql.CallRequest,
) error {
	if args.ModuleSource.Valid {
		return nil
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return fmt.Errorf("current module naming: %w", err)
	}
	mod, err := query.CurrentModule(ctx)
	if err != nil {
		return fmt.Errorf("current module naming: %w", err)
	}
	if mod.Self() == nil || !mod.Self().Source.Valid {
		return errors.New("invalid unset current module source")
	}
	srcID, err := mod.Self().Source.Value.ID()
	if err != nil {
		return fmt.Errorf("current module source ID: %w", err)
	}
	return req.SetArgInput(ctx, "moduleSource", dagql.NewID[*core.ModuleSource](srcID), false)
}

// currentModuleNaming is ModuleSource.naming of the current module's source.
func (s *moduleSchema) currentModuleNaming(
	ctx context.Context,
	_ *core.CurrentModule,
	args currentModuleNamingArgs,
) (*core.ModuleNaming, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	src, err := args.ModuleSource.Value.Load(ctx, dag)
	if err != nil {
		return nil, fmt.Errorf("failed to load current module source: %w", err)
	}
	return src.Self().Naming(), nil
}

// currentModuleGitRef reads the repository on selection; the cache key scopes
// that read to the module load, so later selections reuse it.
func (s *moduleSchema) currentModuleGitRef(
	ctx context.Context,
	_ *core.CurrentModule,
	args currentModuleNamingArgs,
) (inst dagql.Nullable[dagql.ObjectResult[*core.GitRef]], _ error) {
	// The ref's tree is the whole repository at the commit, which is more than
	// the module's own files (markReadsModuleTree). A later call that the cache
	// answers with this ref doesn't run this resolver, so the ref says it too.
	markReadsModuleTree(ctx)
	dagql.MarkResultReadsContext(ctx)

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	srcRes, err := args.ModuleSource.Value.Load(ctx, dag)
	if err != nil {
		return inst, fmt.Errorf("failed to load current module source: %w", err)
	}
	src := srcRes.Self()
	if src.Kind == core.ModuleSourceKindDir {
		return inst, nil
	}
	repo, err := src.LoadContextGit(ctx, dag)
	if errors.Is(err, core.ErrNoGitContext) {
		return inst, nil
	}
	if err != nil {
		return inst, err
	}
	sel := dagql.Selector{Field: "head"}
	if src.Kind == core.ModuleSourceKindGit {
		// Not head, which consults the caller's workspace lock for this
		// remote. Named by its commit, not its branch: asRepository.head
		// resolves the name through the remote's current listing.
		sel = dagql.Selector{Field: "__resolvedRef", Args: []dagql.NamedInput{
			{Name: "name", Value: dagql.String(src.Git.Commit)},
			{Name: "commit", Value: dagql.String(src.Git.Commit)},
		}}
	}
	var ref dagql.ObjectResult[*core.GitRef]
	if err := dag.Select(ctx, repo, &ref, sel); err != nil {
		return inst, fmt.Errorf("failed to load current module git ref: %w", err)
	}
	return dagql.NonNull(ref), nil
}

func (s *moduleSchema) currentModuleGeneratedContextDirectory(
	ctx context.Context,
	mod dagql.ObjectResult[*core.CurrentModule],
	args struct{},
) (inst dagql.Result[*core.Directory], err error) {
	generatedDiff, err := s.currentModuleGeneratedDiff(ctx, mod)
	if err != nil {
		return inst, err
	}
	return generatedDiff.Result, nil
}

// currentModuleGeneratedDiff computes the running module's generated context
// diff, reusing the module's already-loaded dependency DAG. The module is
// already initialized and executing, so its dependencies must not be
// re-resolved from config: that requires network access and, for private git
// dependencies, credentials that the runtime caller does not necessarily hold.
//
// The generated files have no link to the files of the modules loaded from
// git: what a running module reads of itself names no commit, so a function's
// call can be answered at another commit of the module's repository.
func (s *moduleSchema) currentModuleGeneratedDiff(
	ctx context.Context,
	mod dagql.ObjectResult[*core.CurrentModule],
) (res dagql.ObjectResult[*core.Directory], err error) {
	curMod := mod.Self().Module.Self()
	curSrc := curMod.Source.Value
	if curSrc.Self() == nil {
		return res, errors.New("invalid unset current module source")
	}
	return (&moduleSourceSchema{}).generatedContextDiff(ctx, curSrc, curMod.Deps, false)
}

func (s *moduleSchema) currentModuleDependencies(
	ctx context.Context,
	mod *core.CurrentModule,
	args struct{},
) (dagql.ObjectResultArray[*core.Module], error) {
	return moduleDependencyResults(mod.Module.Self().Deps)
}

func (s *moduleSchema) currentModuleContextDirectory(
	ctx context.Context,
	curMod dagql.ObjectResult[*core.CurrentModule],
	args struct{},
) (inst dagql.Result[*core.Directory], err error) {
	err = s.selectCurrentModuleGeneratedContext(ctx, curMod, &inst)
	if err != nil {
		return inst, fmt.Errorf("failed to get context directory: %w", err)
	}
	return inst, nil
}

func (s *moduleSchema) currentModuleSource(
	ctx context.Context,
	curMod dagql.ObjectResult[*core.CurrentModule],
	args struct{},
) (inst dagql.Result[*core.Directory], err error) {
	srcSubpath, err := s.currentModuleSourceSubpath(ctx, curMod.Self(), struct{}{})
	if err != nil {
		return inst, err
	}
	err = s.selectCurrentModuleGeneratedContext(ctx, curMod, &inst,
		dagql.Selector{
			Field: "directory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(srcSubpath)},
			},
		},
	)
	if err != nil {
		return inst, fmt.Errorf("failed to get source directory: %w", err)
	}
	return inst, nil
}

func (s *moduleSchema) currentModuleSourceSubpath(
	ctx context.Context,
	curMod *core.CurrentModule,
	args struct{},
) (string, error) {
	curSrc := curMod.Module.Self().Source.Value
	if curSrc.Self() == nil {
		return "", errors.New("invalid unset current module source")
	}
	if curSrc.Self().SourceSubpath == "" {
		return curSrc.Self().SourceRootSubpath, nil
	}
	return curSrc.Self().SourceSubpath, nil
}

// selectCurrentModuleGeneratedContext applies sels to the module's context
// directory with its generated files on top.
func (s *moduleSchema) selectCurrentModuleGeneratedContext(
	ctx context.Context,
	curMod dagql.ObjectResult[*core.CurrentModule],
	dest any,
	sels ...dagql.Selector,
) error {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return fmt.Errorf("failed to get dag server: %w", err)
	}

	curSrc := curMod.Self().Module.Self().Source.Value
	if curSrc.Self() == nil {
		return errors.New("invalid unset current module source")
	}

	generatedDiff, err := s.currentModuleGeneratedDiff(ctx, curMod)
	if err != nil {
		return fmt.Errorf("failed to get generated context directory: %w", err)
	}
	generatedDiffID, err := generatedDiff.ID()
	if err != nil {
		return fmt.Errorf("failed to get generated context directory ID: %w", err)
	}

	return dag.Select(ctx, curSrc.Self().ContextDirectory, dest,
		append([]dagql.Selector{{
			Field: "withDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String("/")},
				{Name: "source", Value: dagql.NewID[*core.Directory](generatedDiffID)},
			},
		}}, sels...)...,
	)
}

func (s *moduleSchema) currentModuleWorkdir(
	ctx context.Context,
	curMod dagql.ObjectResult[*core.CurrentModule],
	args struct {
		Path string
		core.CopyFilter
	},
) (inst dagql.Result[*core.Directory], err error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	if !filepath.IsLocal(args.Path) {
		return inst, fmt.Errorf("workdir path %q escapes workdir", args.Path)
	}
	args.Path = filepath.Join(sdk.RuntimeWorkdirPath, args.Path)

	err = dag.Select(ctx, dag.Root(), &inst,
		dagql.Selector{
			Field: "host",
		},
		dagql.Selector{
			Field: "directory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(args.Path)},
				{Name: "exclude", Value: asArrayInput(args.Exclude, dagql.NewString)},
				{Name: "include", Value: asArrayInput(args.Include, dagql.NewString)},
				{Name: "gitignore", Value: dagql.Boolean(args.Gitignore)},
			},
		},
	)
	return inst, err
}

func (s *moduleSchema) currentModuleWorkdirFile(
	ctx context.Context,
	curMod dagql.ObjectResult[*core.CurrentModule],
	args struct {
		Path string
	},
) (inst dagql.Result[*core.File], err error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	if !filepath.IsLocal(args.Path) {
		return inst, fmt.Errorf("workdir path %q escapes workdir", args.Path)
	}
	args.Path = filepath.Join(sdk.RuntimeWorkdirPath, args.Path)

	err = dag.Select(ctx, dag.Root(), &inst,
		dagql.Selector{
			Field: "host",
		},
		dagql.Selector{
			Field: "file",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(args.Path)},
			},
		},
	)
	return inst, err
}

func (s *moduleSchema) loadSourceMapResult(ctx context.Context, sourceMap dagql.Optional[core.SourceMapID]) (dagql.ObjectResult[*core.SourceMap], error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return dagql.ObjectResult[*core.SourceMap]{}, fmt.Errorf("failed to get dag server: %w", err)
	}

	if !sourceMap.Valid {
		return dagql.ObjectResult[*core.SourceMap]{}, nil
	}
	sourceMapI, err := sourceMap.Value.Load(ctx, dag)
	if err != nil {
		return dagql.ObjectResult[*core.SourceMap]{}, fmt.Errorf("failed to decode source map: %w", err)
	}
	return sourceMapI, nil
}

func idInput[T dagql.Typed](res dagql.ObjectResult[T]) dagql.ID[T] {
	id, err := res.ID()
	if err != nil {
		panic(err)
	}
	return dagql.NewID[T](id)
}

func optID[T dagql.Typed](res dagql.ObjectResult[T]) dagql.Optional[dagql.ID[T]] {
	id, err := core.OptionalResultIDInput(res)
	if err != nil {
		panic(err)
	}
	return id
}

func optString(v *string) dagql.Optional[dagql.String] {
	if v == nil {
		return dagql.Optional[dagql.String]{}
	}
	return dagql.Opt(dagql.String(*v))
}

type modulePrebuildArgs struct {
	Platform dagql.Optional[core.Platform]
}

func (s *moduleSchema) modulePrebuild(
	ctx context.Context,
	mod dagql.ObjectResult[*core.Module],
	args modulePrebuildArgs,
) (dagql.Nullable[dagql.ObjectResult[*core.File]], error) {
	none := dagql.Null[dagql.ObjectResult[*core.File]]()
	if !mod.Self().Source.Valid {
		return none, nil
	}
	prebuilder, ok := modulePrebuilder(mod.Self().Source.Value.Self())
	if !ok {
		return none, nil
	}
	var platform *core.Platform
	if args.Platform.Valid {
		platform = &args.Platform.Value
	}
	file, ok, err := prebuilder.PrebuildFile(ctx, mod, platform)
	if err != nil || !ok {
		return none, err
	}
	return dagql.NonNull(file), nil
}

func (s *moduleSchema) moduleRuntimeImage(
	ctx context.Context,
	mod dagql.ObjectResult[*core.Module],
	args modulePrebuildArgs,
) (dagql.Nullable[dagql.ObjectResult[*core.Container]], error) {
	none := dagql.Null[dagql.ObjectResult[*core.Container]]()
	if !mod.Self().Source.Valid {
		return none, nil
	}
	prebuilder, ok := modulePrebuilder(mod.Self().Source.Value.Self())
	if !ok {
		return none, nil
	}
	var platform *core.Platform
	if args.Platform.Valid {
		platform = &args.Platform.Value
	}
	image, ok, err := prebuilder.RuntimeImage(ctx, mod, platform)
	if err != nil || !ok {
		return none, err
	}
	return dagql.NonNull(image), nil
}

type moduleEntrypointRuntimeArgs struct {
	// Implementation only names the call.
	Implementation dagql.Optional[core.ModuleID]
	// Module is required (see load), but optional to dagql, which rebuilds a
	// call's arguments from a frame that holds no volatile one.
	Module dagql.Optional[core.ModuleID]
}

func (args moduleEntrypointRuntimeArgs) load(ctx context.Context) (inst dagql.ObjectResult[*core.Module], _ error) {
	if !args.Module.Valid {
		return inst, errors.New("a module's entrypoint runtime is built only for a call of the module")
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	if inst, err = args.Module.Value.Load(ctx, dag); err != nil {
		return inst, fmt.Errorf("failed to load module for its entrypoint runtime: %w", err)
	}
	return inst, nil
}

func (s *moduleSchema) moduleEntrypointRuntimeInputs(
	ctx context.Context,
	_ dagql.ObjectResult[*core.Query],
	args moduleEntrypointRuntimeArgs,
	req *dagql.CallRequest,
) error {
	mod, err := args.load(ctx)
	if err != nil {
		return err
	}
	return core.SetEntrypointRuntimeInputs(ctx, mod.Self(), req)
}

func (s *moduleSchema) moduleEntrypointRuntime(
	ctx context.Context,
	_ dagql.ObjectResult[*core.Query],
	args moduleEntrypointRuntimeArgs,
) (inst dagql.ObjectResult[*core.Container], _ error) {
	mod, err := args.load(ctx)
	if err != nil {
		return inst, err
	}
	if !mod.Self().Source.Valid {
		return inst, fmt.Errorf("module %q has no source", mod.Self().Name())
	}
	src := mod.Self().Source.Value.Self()
	prebuilder, ok := modulePrebuilder(src)
	if !ok {
		return inst, fmt.Errorf("module %q has no entrypoint that declares a runtime", src.ModuleName)
	}
	// A module served from a revision of a Git tree has the commit in its key,
	// so the container is built again at each commit. Its calls at another
	// commit are answered by the record of a call at the first, which has no
	// read of the runtime: the container is given to them only if it was built
	// from nothing the commit decides beyond the module's own files and the
	// workspace's lock, which the record covers.
	var check *dagql.StaticReadCheck
	if src.CarriesRevision() {
		ctx, check = dagql.WithStaticReadCheck(ctx, "Query._moduleEntrypointRuntime")
	}
	inst, declared, err := prebuilder.RuntimeContainer(ctx, mod)
	if err != nil {
		return inst, err
	}
	if !declared {
		return inst, fmt.Errorf("module %q has no entrypoint that declares a runtime", src.ModuleName)
	}
	if check != nil && !check.OnlyStaticAndWorkspaceLock(inst) {
		// Built again for each call, and no function that is given it has a
		// record that another commit's call can be answered from.
		dagql.DeclineReuse(ctx)
	}
	return inst, nil
}

// modulePrebuilder is src's SDK runtime, when it declares a file that every
// call of the module builds on (core.ModulePrebuilder).
func modulePrebuilder(src *core.ModuleSource) (core.ModulePrebuilder, bool) {
	if src == nil || src.SDKImpl == nil {
		return nil, false
	}
	runtimeImpl, ok := src.SDKImpl.AsRuntime()
	if !ok {
		return nil, false
	}
	prebuilder, ok := runtimeImpl.(core.ModulePrebuilder)
	return prebuilder, ok
}

func (s *moduleSchema) moduleImplementationScoped(
	ctx context.Context,
	parentMod dagql.ObjectResult[*core.Module],
	args struct{},
) (inst dagql.ObjectResult[*core.Module], err error) {
	if !parentMod.Self().Source.Valid {
		return inst, fmt.Errorf("failed to get source implementation digest for module: no module source available")
	}
	src := parentMod.Self().Source.Value.Self()
	// What no revision decides, then the revision: StaticImplementationDigest
	// keys the module without the second.
	implementationInputs, err := parentMod.Self().ImplementationInputs(ctx)
	if err != nil {
		return inst, err
	}
	scopedDigestInputs := append([]string{"Module._implementationScoped"}, implementationInputs...)
	// A git module's code can serve modules beside it in its repository, which
	// its own files do not cover; its commit covers the whole tree.
	var changedWorkspace *core.Workspace
	if src.Kind == core.ModuleSourceKindGit && src.Git != nil {
		scopedDigestInputs = append(scopedDigestInputs, "gitCommit:"+src.Git.Commit)
		// Loaded through a workspace, it serves from the workspace's tree, which
		// can carry edits or mounts on top of the commit; the workspace's
		// content identity covers them. Any overlay counts as an edit, even one
		// that changes nothing; a workspace without one keeps the commit's key.
		if ws := src.Workspace.Self(); ws != nil {
			_, edited := ws.OverlayChanges()
			if _, mounted := ws.MountsDir(); edited || mounted {
				changedWorkspace = ws
			}
		}
	}
	// A module served from a git workspace module's tree resolves contextual
	// git to that module's repository, at a commit its own files do not cover.
	if src.Kind == core.ModuleSourceKindDir && src.DirSrc != nil {
		if repo := src.DirSrc.OriginGit.Self(); repo != nil && repo.Remote != nil && repo.Remote.Head != nil {
			scopedDigestInputs = append(scopedDigestInputs, "originGitCommit:"+repo.Remote.Head.SHA)
		}
	}
	if origin := parentMod.Self().OriginInput(); origin != "" {
		scopedDigestInputs = append(scopedDigestInputs, origin)
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, dag, parentMod.Self().Clone())
	if err != nil {
		return inst, err
	}
	return inst.WithDigestOver(ctx, func(digests dagql.InputDigests) (digest.Digest, error) {
		identity, ok, err := changedWorkspace.ContentIdentity(ctx, digests)
		if err != nil {
			return "", fmt.Errorf("failed to get git module workspace identity: %w", err)
		}
		inputs := slices.Clone(scopedDigestInputs)
		if ok {
			inputs = append(inputs, "workspace:"+identity.String())
		}
		return hashutil.HashStrings(inputs...), nil
	}, call.ExtraDigestLabelLookupOnly)
}
