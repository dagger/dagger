package dangv2

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/dagger/dagger/core"
	dangshared "github.com/dagger/dagger/core/sdk/dang/shared"
	"github.com/dagger/dagger/core/sdk/entrypoint"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/telemetryattrs"
	"github.com/dagger/dagger/util/hashutil"
	telemetry "github.com/dagger/otel-go"
	"github.com/vito/dang/v2/pkg/dang"
	"github.com/vito/dang/v2/pkg/hm"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const moduleEntrypointTypeName = "ModuleEntrypoint"

// EntrypointModuleTypes calls types on a built-in Dang module entrypoint.
func EntrypointModuleTypes(
	ctx context.Context,
	deps *core.SchemaBuilder,
	src dagql.ObjectResult[*core.ModuleSource],
	moduleContext dagql.ObjectResult[*core.Module],
) (inst dagql.ObjectResult[*core.Module], rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("get Dagger server for entrypoint types: %w", err)
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, fmt.Errorf("get current query for entrypoint types: %w", err)
	}
	entrySrc, err := entrypoint.ResolveSource(ctx, dag, src)
	if err != nil {
		return inst, err
	}
	schemaJSONFile, err := deps.SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return inst, fmt.Errorf("get entrypoint schema: %w", err)
	}
	nestedClientMetadata, err := dangshared.NewNestedClientMetadata(ctx)
	if err != nil {
		return inst, err
	}
	nestedClientMetadata.SDKEntrypoint = true

	contract := newEntrypointContract(src.Self(), schemaJSONFile, moduleContext.Self())
	var typeDefs dagql.ObjectResultArray[*core.TypeDef]
	var description string
	_, err = evalDangSource(
		ctx,
		query,
		entrySrc,
		schemaJSONFile,
		nestedClientMetadata,
		true, /* inert attachables */
		nil,
		moduleContext,
		false, /* the entrypoint's own types() builds the typedefs */
		contract.runStaged,
		func(ctx context.Context, env dang.ValueScope) ([]byte, error) {
			entrypointName, err := findModuleEntrypoint(env)
			if err != nil {
				return nil, err
			}
			if contract.sources {
				// The engine evaluates sources while the module source loads,
				// which it does only for an entrypoint inside the module.
				local, err := entrypoint.IsLocalSource(ctx, src.Self())
				if err != nil {
					return nil, err
				}
				if !local {
					return nil, fmt.Errorf("%s needs a local entrypoint: entrypoint.source %q is not a path inside the module", EntrypointSourcesMember, src.Self().Entrypoint.Source)
				}
			}
			args, err := contract.workspaceArgs(ctx, dag, src)
			if err != nil {
				return nil, err
			}
			result, err := callEntrypointMethod(ctx, env, entrypointName, "types", moduleContext, args)
			if err != nil {
				return nil, fmt.Errorf("call module entrypoint types: %w", err)
			}
			typeDefs, err = loadEntrypointTypeDefs(ctx, dag, result)
			if err != nil {
				return nil, err
			}
			declared, err := entrypointDeclares(ctx, env, entrypointName, EntrypointDescriptionMember)
			if err != nil || !declared {
				return nil, err
			}
			value, err := callEntrypointMethod(ctx, env, entrypointName, EntrypointDescriptionMember, moduleContext, nil)
			if err != nil {
				return nil, fmt.Errorf("call module entrypoint %s: %w", EntrypointDescriptionMember, err)
			}
			str, ok := value.(dang.StringValue)
			if !ok {
				return nil, fmt.Errorf("module entrypoint %s returned %T instead of a String", EntrypointDescriptionMember, value)
			}
			description = str.Val
			return nil, nil
		},
	)
	if err != nil {
		return inst, convertError(err)
	}
	if err := entrypoint.ValidateConstructors(typeDefs); err != nil {
		return inst, err
	}
	return entrypoint.ModuleFromTypeDefs(ctx, dag, description, typeDefs)
}

// EntrypointDescriptionMember is the optional entrypoint member that returns
// the module's description, as a module SDK's runtime gives it with
// Module.withDescription, such as from the doc comment of the module's
// package. The engine calls it without arguments when it calls types.
const EntrypointDescriptionMember = "description"

type entrypointRuntime struct {
	deps      *core.SchemaBuilder
	modSource dagql.ObjectResult[*core.ModuleSource]
}

// NewEntrypointRuntime returns the built-in Dang module entrypoint runtime.
func NewEntrypointRuntime(
	deps *core.SchemaBuilder,
	source dagql.ObjectResult[*core.ModuleSource],
) core.ModuleRuntime {
	return &entrypointRuntime{deps: deps, modSource: source}
}

func (r *entrypointRuntime) AsContainer() (dagql.ObjectResult[*core.Container], bool) {
	return dagql.ObjectResult[*core.Container]{}, false
}

func (r *entrypointRuntime) Call(
	ctx context.Context,
	execMD *engineutil.ExecutionMetadata,
	fnCall *core.FunctionCall,
	moduleContext dagql.ObjectResult[*core.Module],
) (rerr error) {
	defer func() {
		if rerr != nil {
			rerr = convertError(rerr)
		}
	}()

	fnCall.SetModuleProcess()
	fnCall.SetProcessSpanContext(dagql.UserFacingSpanContext(ctx))

	ctx, span := core.Tracer(ctx).Start(ctx, "call module entrypoint", telemetry.Internal(), telemetry.Encapsulate(),
		trace.WithAttributes(attribute.Bool(telemetryattrs.UIFunctionPlumbingAttr, true)))
	// A function that failed with an error of its own fails its call, not
	// the plumbing that ran it, which did its job: the error is the
	// function's, on the function call's span.
	var functionFailed bool
	defer func() {
		if functionFailed {
			span.End()
			return
		}
		core.EndCallSpan(ctx, span, &rerr)
	}()
	fnCall.SetPlumbingSpanContext(span.SpanContext())

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return fmt.Errorf("get Dagger server for entrypoint call: %w", err)
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return fmt.Errorf("get current query for entrypoint call: %w", err)
	}
	entrySrc, err := entrypoint.ResolveSource(ctx, dag, r.modSource)
	if err != nil {
		return err
	}
	schemaJSONFile, err := r.deps.SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return fmt.Errorf("get entrypoint schema: %w", err)
	}
	nestedClientMetadata, err := dangshared.NewNestedClientMetadata(ctx)
	if err != nil {
		return err
	}
	nestedClientMetadata.SDKEntrypoint = true

	contract := newEntrypointContract(r.modSource.Self(), schemaJSONFile, moduleContext.Self())
	var resultJSON []byte
	_, err = evalDangSource(
		ctx,
		query,
		entrySrc,
		schemaJSONFile,
		nestedClientMetadata,
		true, /* inert attachables */
		fnCall,
		moduleContext,
		false, /* a function call reads no object directives */
		contract.runStaged,
		func(ctx context.Context, env dang.ValueScope) ([]byte, error) {
			entrypointName, err := findModuleEntrypoint(env)
			if err != nil {
				return nil, err
			}
			callArgs, err := contract.workspaceArgs(ctx, dag, r.modSource)
			if err != nil {
				return nil, err
			}
			fnArgs, err := entrypoint.FunctionArgsJSON(fnCall.InputArgs)
			if err != nil {
				return nil, err
			}
			callArgs = append(callArgs,
				entrypoint.StringCallArg("receiverType", fnCall.ParentName),
				entrypoint.JSONScalarCallArg("receiverValue", fnCall.Parent),
				entrypoint.StringCallArg("fnName", fnCall.Name),
				entrypoint.JSONScalarCallArg("fnArgs", fnArgs),
			)
			// An exec that the entrypoint starts is cached by its own recipe,
			// which misses the call's implicit inputs, such as the clients the
			// workspace declares. An entrypoint keys its module process's exec
			// on the call by declaring a nullable callDigest argument; one
			// that does not declare it never receives it. The contract: an
			// entrypoint that declares it sets core.ModuleCallDigestEnv to it
			// on the exec that runs the function, and on no other, and the
			// engine treats that exec as the module process (see
			// core.ModuleCallDigestEnv).
			//
			// That exec is the function's run, as a container runtime's exec
			// is, and like it, it answers only the evaluation that made it:
			// callDigest is the call's recipe digest with a value of this
			// evaluation's own. What the process was given and what it
			// returns name results by handle, numbers in this engine
			// process's cache: served to another evaluation, from another
			// session, after a restart or from another engine, they name
			// results that may be gone, or another call's, of any type. What
			// the cache keeps and shares is the call's result, whose
			// references persistence and import map to each engine's own.
			// So dagql's cache policy alone decides when the function runs:
			// whenever dagql evaluates the call, also after a failed attempt
			// or a pruned or expired result. A call that tracks what its work
			// borrows is no exception: its result requires what it borrowed.
			if execMD != nil && execMD.CallDigest != "" {
				callDigest := hashutil.HashStrings(execMD.CallDigest.String(), rand.Text())
				callArgs = append(callArgs, entrypoint.StringCallArg("callDigest", callDigest.String()))
				// The digest so marks the module process's exec (see
				// core.IsModuleProcessExec). An entrypoint that declares no
				// callDigest can't, and every exec it starts is taken for the
				// process.
				declared, err := entrypointMemberTakes(ctx, env, entrypointName, "call", "callDigest")
				if err != nil {
					return nil, err
				}
				if declared {
					fnCall.SetProcessCallDigest(callDigest.String())
				}
			}
			// The call builds its prebuild file first, if the entrypoint declares
			// one (see buildEntrypointPrebuild).
			prebuilds, err := entrypointDeclares(ctx, env, entrypointName, EntrypointPrebuildMember)
			if err != nil {
				return nil, err
			}
			if prebuilds {
				if err := buildEntrypointPrebuild(ctx, env, entrypointName, moduleContext); err != nil {
					return nil, err
				}
			}
			result, err := callEntrypointMethod(ctx, env, entrypointName, "call", moduleContext, callArgs)
			if err != nil {
				if fnErr, ok := moduleProcessFunctionError(ctx, fnCall, err); ok {
					functionFailed = true
					return nil, fnErr
				}
				return nil, returnRaisedError(ctx, fnCall, err)
			}
			resultJSON, err = entrypointJSONResult(result)
			return nil, err
		},
	)
	if err != nil {
		return err
	}
	return fnCall.ReturnValue(ctx, core.JSON(resultJSON))
}

// EntrypointPrebuildMember is the optional entrypoint member that returns the
// file every call of the module builds on, such as the module's compiled
// binary. The engine calls it without arguments for its own calls, and with
// a platform, as a string such as "linux/arm64", for the calls of an engine
// of another platform, as an engine image of that platform ships: a member
// that takes no platform declares no file for another. Since the file
// doesn't depend on a call, the
// engine can build it ahead of the module's first call, and a call that
// builds on the same file then finds it built or joins its build.
const EntrypointPrebuildMember = "prebuild"

// EntrypointRuntimeImageMember is the optional entrypoint member that returns
// the image every call of the module runs its process in, which the call
// starts its container from. The engine calls it as it calls
// EntrypointPrebuildMember, with a platform for another platform's engine.
// What a fresh engine fetches before the module's first call, such as an
// engine image pre-warms, is then read from the module, not from its
// entrypoint's text.
const EntrypointRuntimeImageMember = "runtimeImage"

// EntrypointPrebuildFile returns the file of mod's built-in Dang module
// entrypoint's prebuild member, not yet built, or false when the entrypoint
// declares no such member. The entrypoint runs as the module's calls see it:
// currentModule is mod.
func EntrypointPrebuildFile(
	ctx context.Context,
	mod dagql.ObjectResult[*core.Module],
	platform *core.Platform,
) (file dagql.ObjectResult[*core.File], declared bool, rerr error) {
	declared, rerr = evalEntrypointMember(ctx, mod, EntrypointPrebuildMember, platform, func(ctx context.Context, dag *dagql.Server, value dang.Value) (err error) {
		file, err = loadEntrypointObject[*core.File](ctx, dag, EntrypointPrebuildMember, value)
		return err
	})
	return file, declared, rerr
}

// EntrypointRuntimeImage returns the container of mod's built-in Dang module
// entrypoint's runtimeImage member, not yet pulled, or false when the
// entrypoint declares no such member, as EntrypointPrebuildFile returns its
// prebuild file.
func EntrypointRuntimeImage(
	ctx context.Context,
	mod dagql.ObjectResult[*core.Module],
	platform *core.Platform,
) (image dagql.ObjectResult[*core.Container], declared bool, rerr error) {
	declared, rerr = evalEntrypointMember(ctx, mod, EntrypointRuntimeImageMember, platform, func(ctx context.Context, dag *dagql.Server, value dang.Value) (err error) {
		image, err = loadEntrypointObject[*core.Container](ctx, dag, EntrypointRuntimeImageMember, value)
		return err
	})
	return image, declared, rerr
}

// evalEntrypointMember calls member of mod's built-in Dang module entrypoint,
// a member that takes no arguments but an optional platform, and passes its
// value to load. It reports false, without calling load, when the entrypoint
// declares no such member. The entrypoint runs as the module's calls see it:
// currentModule is mod.
func evalEntrypointMember(
	ctx context.Context,
	mod dagql.ObjectResult[*core.Module],
	member string,
	platform *core.Platform,
	load func(context.Context, *dagql.Server, dang.Value) error,
) (declared bool, rerr error) {
	defer func() {
		if rerr != nil {
			rerr = convertError(rerr)
		}
	}()
	if !mod.Self().Source.Valid {
		return false, fmt.Errorf("module %q has no source", mod.Self().Name())
	}
	src := mod.Self().Source.Value
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return false, fmt.Errorf("get Dagger server for entrypoint %s: %w", member, err)
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return false, fmt.Errorf("get current query for entrypoint %s: %w", member, err)
	}
	entrySrc, err := entrypoint.ResolveSource(ctx, dag, src)
	if err != nil {
		return false, err
	}
	schemaJSONFile, err := mod.Self().SDKDeps().SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return false, fmt.Errorf("get entrypoint schema: %w", err)
	}
	nestedClientMetadata, err := dangshared.NewNestedClientMetadata(ctx)
	if err != nil {
		return false, err
	}
	nestedClientMetadata.SDKEntrypoint = true

	// An exec the member starts is keyed as the module's calls key their
	// build execs, so the result it returns is the one the module's calls
	// build (see markMemberProcess).
	fnCall := &core.FunctionCall{Name: member}

	contract := newEntrypointContract(src.Self(), schemaJSONFile, mod.Self())
	_, err = evalDangSource(
		ctx,
		query,
		entrySrc,
		schemaJSONFile,
		nestedClientMetadata,
		true, /* inert attachables */
		fnCall,
		mod,
		false, /* the member reads no object directives */
		contract.runStaged,
		func(ctx context.Context, env dang.ValueScope) ([]byte, error) {
			entrypointName, err := findModuleEntrypoint(env)
			if err != nil {
				return nil, err
			}
			declared, err = entrypointDeclares(ctx, env, entrypointName, member)
			if err != nil || !declared {
				return nil, err
			}
			if err := markMemberProcess(ctx, env, entrypointName, fnCall); err != nil {
				return nil, err
			}
			// Another platform's is the member's with that platform as its
			// argument; this engine's, the member's without one, as every
			// entrypoint that declares it takes it.
			var args []*core.FunctionCallArgValue
			if platform != nil {
				// A member that takes no platform answers for this engine's,
				// whatever it is given.
				takes, err := entrypointMemberTakes(ctx, env, entrypointName, member, "platform")
				if err != nil {
					return nil, err
				}
				if !takes {
					return nil, fmt.Errorf("module entrypoint %s takes no platform: it answers for this engine's platform only, not %s", member, platform.Format())
				}
				value, err := json.Marshal(platform.Format())
				if err != nil {
					return nil, err
				}
				args = append(args, &core.FunctionCallArgValue{Name: "platform", Value: core.JSON(value)})
			}
			value, err := callEntrypointMethod(ctx, env, entrypointName, member, mod, args)
			if err != nil {
				return nil, fmt.Errorf("call module entrypoint %s: %w", member, err)
			}
			return nil, load(ctx, dag, value)
		},
	)
	if err != nil {
		return false, err
	}
	return declared, nil
}

// buildEntrypointPrebuild builds the file of the entrypoint's prebuild member,
// when it declares one, for a call of the module, before the call runs: under
// a span of its own, which stands for the build's work wherever it shows,
// such as in the breadcrumb of a build error. The call builds on the same
// file, so its own build then finds it built; a build that fails fails the
// call from here, with the build's error.
//
// It runs in the call's evaluation, after the call's callDigest is set, so
// the build's execs are keyed as the call's own build execs, and taken for
// the module process only as those are (see core.IsModuleProcessExec).
func buildEntrypointPrebuild(
	ctx context.Context,
	env dang.ValueScope,
	entrypointName string,
	moduleContext dagql.ObjectResult[*core.Module],
) (rerr error) {
	ctx, span := core.Tracer(ctx).Start(ctx, "build "+moduleContext.Self().Name(), telemetry.Encapsulate())
	defer telemetry.EndWithCause(span, &rerr)
	value, err := callEntrypointMethod(ctx, env, entrypointName, EntrypointPrebuildMember, moduleContext, nil)
	if err != nil {
		return err
	}
	file, ok := value.(dang.GraphQLValue)
	if !ok || file.TypeName != (&core.File{}).Type().Name() {
		return fmt.Errorf("module entrypoint %s returned %T instead of a File", EntrypointPrebuildMember, value)
	}
	var synced string
	return file.QueryChain.Select("sync").Client(file.Client).Bind(&synced).Execute(ctx)
}

// markMemberProcess makes the execs that fnCall, the evaluation of an
// entrypoint member, starts keyed as the entrypoint's calls key their build
// execs. A call of an entrypoint that declares a callDigest marks its module
// process, and its other execs don't serve the module (see
// core.IsModuleProcessExec); a member starts no module process, so neither do
// its execs. A call of one that declares none takes every exec it starts for
// the module process, so the member's do too.
func markMemberProcess(ctx context.Context, env dang.ValueScope, entrypointName string, fnCall *core.FunctionCall) error {
	marks, err := entrypointMemberTakes(ctx, env, entrypointName, "call", "callDigest")
	if err != nil {
		return err
	}
	if !marks {
		fnCall.SetModuleProcess()
	}
	return nil
}

// loadEntrypointObject loads the object of type T that the entrypoint's
// member returned as value.
func loadEntrypointObject[T dagql.Typed](ctx context.Context, dag *dagql.Server, member string, value dang.Value) (dagql.ObjectResult[T], error) {
	var inst dagql.ObjectResult[T]
	var zero T
	typeName := zero.Type().Name()
	object, ok := value.(dang.GraphQLValue)
	if !ok || object.TypeName != typeName {
		return inst, fmt.Errorf("module entrypoint %s returned %T instead of a %s", member, value, typeName)
	}
	encoded, err := object.ID(ctx)
	if err != nil {
		return inst, fmt.Errorf("get module entrypoint %s %s ID: %w", member, typeName, err)
	}
	var id dagql.ID[T]
	if err := id.Decode(encoded); err != nil {
		return inst, fmt.Errorf("decode module entrypoint %s %s ID: %w", member, typeName, err)
	}
	return id.Load(ctx, dag)
}

// moduleEntrypointInterface is the contract of an entrypoint that declares no
// sources. call may also declare a nullable callDigest argument, which keys
// the exec that runs the function on the call; an entrypoint that declares it
// sets core.ModuleCallDigestEnv to it on that exec and on no other, so the
// engine treats that exec as the module process.
const moduleEntrypointInterface = `interface ModuleEntrypoint {
  types(workspace: Workspace!): [TypeDef!]!
  call(
    workspace: Workspace!
    receiverType: String!
    receiverValue: JSON
    fnName: String!
    fnArgs: JSON!
  ): JSON!
}
`

// sourcesEntrypointInterface is the contract of an entrypoint that declares
// sources. types and call read the module through currentModule, whose context
// is what sources returned, so they get no workspace: a workspace read there
// would escape every cache key. Dang accepts an extra nullable argument, so an
// entrypoint that also runs on an engine with the other contract can keep a
// nullable workspace argument, and call can declare callDigest as with the
// other contract (see moduleEntrypointInterface).
const sourcesEntrypointInterface = `interface ModuleEntrypoint {
  sources(workspace: Workspace!): Directory!
  types: [TypeDef!]!
  call(
    receiverType: String!
    receiverValue: JSON
    fnName: String!
    fnArgs: JSON!
  ): JSON!
}
`

// entrypointContract is stateful because the contract is known only once
// runStaged reads the entrypoint, which evalDangSource mounts.
type entrypointContract struct {
	// dangVersion is the Dang version the entrypoint is written in
	// (ModuleSource.DangVersion).
	dangVersion string
	// engineVersion, schema and moduleKey are what the entrypoint is compiled
	// against, besides its files: see runPreparedDangDir.
	engineVersion string
	schema        dagql.Result[*core.File]
	moduleKey     string
	// sources is whether the entrypoint declares the sources member.
	sources bool
}

// newEntrypointContract returns the contract of the entrypoint of mod, whose
// source is src, evaluated against the API in the file schema.
func newEntrypointContract(src *core.ModuleSource, schema dagql.Result[*core.File], mod *core.Module) *entrypointContract {
	return &entrypointContract{
		dangVersion:   src.DangVersion,
		engineVersion: src.EngineVersion,
		schema:        schema,
		moduleKey:     preparedDangKey("entrypoint", mod.Name(), mod.OriginalName),
	}
}

// runStaged runs the entrypoint whose files are staged in source, a directory
// of regular files the engine owns. The program is compiled once for the calls
// of a session (see runPreparedDangDir). It queries with the client of the call
// that runs it (see dangCallClient).
func (c *entrypointContract) runStaged(ctx context.Context, source stagedDangSource) (dang.ValueScope, error) {
	// The sources check parses through the syntax cache at the version on
	// ctx, so set the entrypoint's version before it, not only for the run.
	ctx, err := contextWithEntrypointVersion(ctx, c.dangVersion)
	if err != nil {
		return nil, err
	}
	if c.sources, err = stagedEntrypointDeclaresSources(ctx, source.dir); err != nil {
		return nil, err
	}
	program, err := stageEntrypointProgram(ctx, source.dir, c.sources)
	if err != nil {
		return nil, err
	}
	defer program.release()
	env, _, err := runPreparedDangDir(withDangSyntaxCache(ctx), program, c.engineVersion, c.schema, c.moduleKey)
	return env, err
}

// stageEntrypointProgram stages the entrypoint's files in dir with the
// entrypoint interface beside them, which is the program the engine runs.
func stageEntrypointProgram(ctx context.Context, dir string, sources bool) (stagedDangSource, error) {
	files, err := readConfinedDangFiles(dir, ".")
	if err != nil {
		return stagedDangSource{}, fmt.Errorf("read module entrypoint source: %w", err)
	}
	for _, file := range files {
		if file.name == entrypointInterfaceFile {
			return stagedDangSource{}, fmt.Errorf("install module entrypoint interface: %s: %w", file.name, os.ErrExist)
		}
	}
	iface := moduleEntrypointInterface
	if sources {
		iface = sourcesEntrypointInterface
	}
	files = append(files, dangSourceFile{name: entrypointInterfaceFile, content: []byte(iface)})
	return stageDangFiles(ctx, files, ".", "entrypoint")
}

func (c *entrypointContract) workspaceArgs(
	ctx context.Context,
	dag *dagql.Server,
	src dagql.ObjectResult[*core.ModuleSource],
) ([]*core.FunctionCallArgValue, error) {
	if c.sources {
		return nil, nil
	}
	workspace, err := entrypoint.Workspace(ctx, dag, src)
	if err != nil {
		return nil, err
	}
	arg, err := entrypoint.WorkspaceCallArg(workspace)
	if err != nil {
		return nil, err
	}
	return []*core.FunctionCallArgValue{arg}, nil
}

// copyEntrypointDir copies the entrypoint's top-level Dang files, and nothing
// else, to a new temporary directory, where the engine installs the
// entrypoint interface beside them and runs them. The caller removes it.
//
// sourceDir is the root the files are read in, as readConfinedDangFiles reads
// them: a link in the entrypoint's source resolves within the directory the
// engine loaded it as.
func copyEntrypointDir(sourceDir string) (_ string, rerr error) {
	files, err := readConfinedDangFiles(sourceDir, ".")
	if err != nil {
		return "", fmt.Errorf("read module entrypoint source: %w", err)
	}
	dir, err := os.MkdirTemp("", "dagger-module-entrypoint-")
	if err != nil {
		return "", fmt.Errorf("create module entrypoint directory: %w", err)
	}
	defer func() {
		if rerr != nil {
			os.RemoveAll(dir)
		}
	}()
	for _, file := range files {
		if err := os.WriteFile(filepath.Join(dir, file.name), file.content, 0o600); err != nil {
			return "", fmt.Errorf("copy module entrypoint file %q: %w", file.name, err)
		}
	}
	return dir, nil
}

const entrypointInterfaceFile = "__module_entrypoint.dang"

// runCopiedEntrypoint installs the entrypoint interface in dir, a copy from
// copyEntrypointDir, and runs it.
func runCopiedEntrypoint(ctx context.Context, dir string, sources bool) (dang.ValueScope, error) {
	ctx = withDangSyntaxCache(ctx)
	contractPath := filepath.Join(dir, entrypointInterfaceFile)
	contract, err := os.OpenFile(contractPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, fmt.Errorf("install module entrypoint interface: %w", err)
	}
	iface := moduleEntrypointInterface
	if sources {
		iface = sourcesEntrypointInterface
	}
	if _, err := contract.WriteString(iface); err != nil {
		contract.Close()
		return nil, fmt.Errorf("write module entrypoint interface: %w", err)
	}
	if err := contract.Close(); err != nil {
		return nil, fmt.Errorf("close module entrypoint interface: %w", err)
	}
	return dang.RunDir(ctx, dir, false)
}

func findModuleEntrypoint(env dang.ValueScope) (string, error) {
	module, ok := dangEvalModule(env)
	if !ok {
		return "", fmt.Errorf("module entrypoint source did not create a Dang module")
	}
	entrypointInterface, found := module.NamedType(moduleEntrypointTypeName)
	if !found {
		return "", fmt.Errorf("module entrypoint interface is not available")
	}

	var matches []string
	for _, binding := range env.Bindings(dang.PublicVisibility) {
		if !isDangLocalValueBinding(env, binding.Key, false) {
			continue
		}
		constructor, ok := binding.Value.(*dang.ConstructorFunction)
		if !ok || !constructor.ObjectType.ImplementsInterface(entrypointInterface) {
			continue
		}
		args, ok := constructor.FnType.Arg().(*dang.RecordType)
		if !ok || len(args.Fields) != 0 {
			return "", fmt.Errorf("module entrypoint %q must have a zero-argument constructor", binding.Key)
		}
		matches = append(matches, binding.Key)
	}

	switch len(matches) {
	case 0:
		return "", fmt.Errorf("module entrypoint source must define one type that implements %s", moduleEntrypointTypeName)
	case 1:
		return matches[0], nil
	default:
		return "", fmt.Errorf("module entrypoint source defines multiple %s types: %s", moduleEntrypointTypeName, strings.Join(matches, ", "))
	}
}

// entrypointType returns the entrypoint's type.
func entrypointType(ctx context.Context, env dang.ValueScope, entrypointName string) (*dang.Type, error) {
	base, found, err := env.Lookup(ctx, entrypointName)
	if err != nil {
		return nil, fmt.Errorf("lookup module entrypoint %s: %w", entrypointName, err)
	}
	constructor, ok := base.(*dang.ConstructorFunction)
	if !found || !ok {
		return nil, fmt.Errorf("module entrypoint %s is not a type", entrypointName)
	}
	return constructor.ObjectType, nil
}

// entrypointDeclares reports whether the entrypoint declares the public
// member.
func entrypointDeclares(ctx context.Context, env dang.ValueScope, entrypointName, member string) (bool, error) {
	typ, err := entrypointType(ctx, env, entrypointName)
	if err != nil {
		return false, err
	}
	_, found := typ.SchemeOf(member)
	return found && typ.Visibility(member) >= dang.PublicVisibility, nil
}

// entrypointMemberTakes reports whether the entrypoint's member takes the
// argument arg.
func entrypointMemberTakes(ctx context.Context, env dang.ValueScope, entrypointName, member, arg string) (bool, error) {
	typ, err := entrypointType(ctx, env, entrypointName)
	if err != nil {
		return false, err
	}
	scheme, found := typ.SchemeOf(member)
	if !found {
		return false, fmt.Errorf("module entrypoint %s has no member %s", entrypointName, member)
	}
	t, _ := scheme.Type()
	fn, ok := t.(*hm.FunctionType)
	if !ok {
		return false, nil
	}
	args, ok := fn.Arg().(*dang.RecordType)
	if !ok {
		return false, nil
	}
	for _, field := range args.Fields {
		if field.Key == arg {
			return true, nil
		}
	}
	return false, nil
}

func callEntrypointMethod(
	ctx context.Context,
	env dang.ValueScope,
	entrypointName string,
	method string,
	moduleContext dagql.ObjectResult[*core.Module],
	args []*core.FunctionCallArgValue,
) (dang.Value, error) {
	return callDangFunction(ctx, env, &core.FunctionCall{
		Name:       method,
		ParentName: entrypointName,
		Parent:     core.JSON("{}"),
		InputArgs:  args,
	}, dangModule{
		name:         moduleContext.Self().Name(),
		originalName: moduleContext.Self().OriginalName,
		namer:        moduleContext.Self().Namer(),
	}, nil)
}

func entrypointJSONResult(value dang.Value) ([]byte, error) {
	switch value := value.(type) {
	case dang.ScalarValue:
		if value.ScalarType == nil {
			return nil, fmt.Errorf("module entrypoint call returned an untyped scalar instead of JSON")
		}
		if value.ScalarType.Name() != "JSON" {
			return nil, fmt.Errorf("module entrypoint call returned scalar %q instead of JSON", value.ScalarType.Name())
		}
		if !json.Valid([]byte(value.Val)) {
			return nil, fmt.Errorf("module entrypoint call returned invalid JSON")
		}
		return []byte(value.Val), nil
	case dang.NullValue:
		return []byte("null"), nil
	default:
		return nil, fmt.Errorf("module entrypoint call returned %T instead of JSON", value)
	}
}

func loadEntrypointTypeDefs(
	ctx context.Context,
	dag *dagql.Server,
	value dang.Value,
) (dagql.ObjectResultArray[*core.TypeDef], error) {
	list, ok := value.(dang.ListValue)
	if !ok {
		return nil, fmt.Errorf("module entrypoint types returned %T instead of a [TypeDef!]! list", value)
	}
	typeDefs := make(dagql.ObjectResultArray[*core.TypeDef], 0, len(list.Elements))
	for i, element := range list.Elements {
		object, ok := element.(dang.GraphQLValue)
		if !ok || object.TypeName != "TypeDef" {
			return nil, fmt.Errorf("module entrypoint types element %d is %T instead of TypeDef", i, element)
		}
		encoded, err := object.ID(ctx)
		if err != nil {
			return nil, fmt.Errorf("get module entrypoint type %d ID: %w", i, err)
		}
		var id dagql.ID[*core.TypeDef]
		if err := id.Decode(encoded); err != nil {
			return nil, fmt.Errorf("decode module entrypoint type %d ID: %w", i, err)
		}
		typeDef, err := id.Load(ctx, dag)
		if err != nil {
			return nil, fmt.Errorf("load module entrypoint type %d: %w", i, err)
		}
		typeDefs = append(typeDefs, typeDef)
	}
	return typeDefs, nil
}

var _ core.ModuleRuntime = (*entrypointRuntime)(nil)
