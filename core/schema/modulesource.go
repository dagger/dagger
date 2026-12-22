package schema

import (
	"bytes"
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/dagger/dagger/core"
	"github.com/dagger/dagger/core/gitref"
	"github.com/dagger/dagger/core/modules"
	"github.com/dagger/dagger/core/sdk"
	dangv2 "github.com/dagger/dagger/core/sdk/dang/v2"
	"github.com/dagger/dagger/core/sdk/entrypoint"
	"github.com/dagger/dagger/core/sdk/sdkmeta"
	"github.com/dagger/dagger/core/workspace"
	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/dagql/call"
	"github.com/dagger/dagger/engine"
	"github.com/dagger/dagger/engine/client/pathutil"
	"github.com/dagger/dagger/engine/engineutil"
	"github.com/dagger/dagger/engine/slog"
	"github.com/dagger/dagger/util/gitutil"
	"github.com/dagger/dagger/util/hashutil"
	telemetry "github.com/dagger/otel-go"
	"github.com/opencontainers/go-digest"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type ErrSDKRuntimeNotImplemented struct {
	SDK string
}

func (err ErrSDKRuntimeNotImplemented) Error() string {
	return fmt.Sprintf("%q SDK does not support defining and executing functions", err.SDK)
}

type ErrSDKCodegenNotImplemented struct {
	SDK string
}

func (err ErrSDKCodegenNotImplemented) Error() string {
	return fmt.Sprintf("%q SDK does not support module generation", err.SDK)
}

type ErrSDKClientGeneratorNotImplemented struct {
	SDK string
}

func (err ErrSDKClientGeneratorNotImplemented) Error() string {
	return fmt.Sprintf("%q SDK does not support client generation", err.SDK)
}

type moduleSourceSchema struct{}

var _ SchemaResolvers = &moduleSourceSchema{}

// loadModuleSourceSDK loads the SDK a module source names. It is replaceable
// so unit tests, whose servers have no engine image to load a built-in SDK
// module from, can stand one in.
var loadModuleSourceSDK = func(ctx context.Context, query *core.Query, cfg *core.SDKConfig, src *core.ModuleSource) (core.SDK, error) {
	return sdk.NewLoader().SDKForModule(ctx, query, cfg, src)
}

func (s *moduleSourceSchema) Install(dag *dagql.Server) {
	identifyModuleSourceResults(dagql.Fields[*core.Query]{
		dagql.NodeFunc("moduleSource", s.moduleSource).
			WithInput(dagql.PerClientInput).
			Doc(`Create a new module source instance from a source ref string`).
			Args(
				dagql.Arg("refString").Doc(`The string ref representation of the module source`),
				dagql.Arg("version").
					Doc(`Version query for a Git module source.`).
					View(AfterVersion(workspace.VersionQueriesVersion)),
				dagql.Arg("refPin").Doc(`The pinned version of the module source`),
				dagql.Arg("disableFindUp").Doc(`If true, do not attempt to find a module config file in a parent directory of the provided path. Only relevant for local module sources.`),
				dagql.Arg("allowNotExists").Doc(`If true, do not error out if the provided ref string is a local path and does not exist yet. Useful when initializing new modules in directories that don't exist yet.`),
				dagql.Arg("requireKind").Doc(`If set, error out if the ref string is not of the provided requireKind.`),
			),
	}).Install(dag)

	identifyModuleSourceResults(dagql.Fields[*core.Directory]{
		dagql.NodeFunc("asModule", s.directoryAsModule).
			Doc(`Load the directory as a Dagger module source`).
			Args(
				dagql.Arg("sourceRootPath").Doc(
					`An optional subpath of the directory which contains the module's configuration file.`,
					`If not set, the module source code is loaded from the root of the directory.`),
			),
		dagql.NodeFunc("asModuleSource", s.directoryAsModuleSource).
			WithInput(dagql.PerClientInput).
			Doc(`Load the directory as a Dagger module source`).
			Args(
				dagql.Arg("sourceRootPath").Doc(
					`An optional subpath of the directory which contains the module's configuration file.`,
					`If not set, the module source code is loaded from the root of the directory.`),
				// Args puts listed arguments first: list them all to keep their positions.
				dagql.Arg("workspace"),
				dagql.Arg("allowNotExists"),
				dagql.Arg("originRoot"),
				dagql.Arg("originHostPath").View(AfterVersion("v1.0.0-beta.26")),
				dagql.Arg("originGit").View(AfterVersion("v1.0.0-beta.26")),
			),
	}).Install(dag)

	// These ModuleSource and GeneratedCode fields are spelled
	// withSDK, introspectionSchemaJSON, clientSchemaIntrospectionJSON, htmlURL,
	// htmlRepoURL, withVCSGeneratedPaths and withVCSIgnoredPaths in views
	// before engine.IdentifierCasingVersion.
	// Reloads the calling client's user defaults (its .env), so it is keyed
	// per client, as withName is.
	withSDKField := dagql.Func("withSdk", s.moduleSourceWithSDK).
		WithInput(dagql.PerClientInput).
		Doc(`Update the module source with a new SDK.`).
		Args(
			dagql.Arg("source").Doc(`The SDK source to set.`),
		)
	introspectionSchemaJSONField := dagql.NodeFunc("introspectionSchemaJson", s.moduleSourceIntrospectionSchemaJSON).
		Doc(`The introspection schema JSON file for this module source.`,
			`This file represents the schema visible to the module's source code, including all core types and those from the dependencies.`,
			`Note: this is in the context of a module, so some core types may be hidden.`)
	clientSchemaIntrospectionJSONField := func(introspectionSchemaJSON string) dagql.Field[*core.ModuleSource] {
		return dagql.NodeFunc("clientSchemaIntrospectionJson", s.moduleSourceClientSchemaIntrospectionJSON).
			View(AfterVersion("v1.0.0-0")).
			Doc(`The client-facing introspection schema JSON file for this module source.`,
				`This is the schema consumed by client codegen: unlike `+introspectionSchemaJSON+` (the module-facing schema), it hides no core types and installs this module (reached via dag.<moduleName>) so a generated client can bind it. The module's dependencies are excluded: a client is generated for a single module plus core, not its dependency graph.`).
			Args(
				dagql.Arg("clientVersion").View(AfterVersion("v1.0.0-beta.26")).Doc(
					`The engine version of the client the schema is generated for, e.g. the engineVersion of the module that depends on this one: core is described as that client sees it, capped at this engine's version.`,
					`This module is still loaded at the engine version it declares, and so named by its own naming rules, as the engine serves it to such a client. Defaults to this module's own engine version.`,
					`Use this rather than withEngineVersion, which makes this module declare another version and so changes its names.`),
			)
	}
	htmlURLField := dagql.Func("htmlUrl", s.moduleSourceHTMLURL).
		Doc(`The URL to the source's git repo in a web browser. Only valid for git sources.`)
	htmlRepoURLField := dagql.Func("htmlRepoUrl", s.moduleSourceHTMLRepoURL).
		Doc(`The URL to access the web view of the repository (e.g., GitHub, GitLab, Bitbucket).`)
	withVCSGeneratedPathsField := dagql.Func("withVcsGeneratedPaths", s.generatedCodeWithVCSGeneratedPaths).
		Doc(`Set the list of paths to mark generated in version control.`)
	withVCSIgnoredPathsField := dagql.Func("withVcsIgnoredPaths", s.generatedCodeWithVCSIgnoredPaths).
		Doc(`Set the list of paths to ignore in version control.`)

	identifyModuleSourceResults(identifyWorkspaceResults(dagql.Fields[*core.ModuleSource]{
		// sync is used by external dependencies like daggerverse
		Syncer[*core.ModuleSource]().
			Doc(`Forces evaluation of the module source, including any loading into the engine and associated validation.`),

		dagql.Func("sourceSubpath", s.moduleSourceSubpath).
			Doc(`The path to the directory containing the module's source code, relative to the context directory.`),

		dagql.Func("originalSubpath", s.moduleSourceOriginalSubpath).
			Doc(`The original subpath used when instantiating this module source, relative to the context directory.`),

		dagql.Func("userDefaults", s.moduleSourceUserDefaults).
			Doc(`User-defined defaults read from local .env files`),

		dagql.Func("digest", s.moduleSourceDigest).
			Doc(`A content-hash of the module source. Module sources with the same digest will output the same generated context and convert into the same module instance.`),

		// NOTE: if/when this turns public, think about a less confusing and future proof name: `includes`, `includePaths`, `includePatterns`
		// which would be relative to the context directory, while the same suggestions with an `original` prefix could mean the `Include` field
		// as it was in the dagger.json.
		dagql.Func("_rebasedIncludePaths", s.moduleSourceRebasedIncludePaths).
			Doc(`List of include paths from dagger.json, relative to the context directory.`),

		dagql.Func("withSourceSubpath", s.moduleSourceWithSourceSubpath).
			WithInput(dagql.PerClientInput).
			Doc(`Update the module source with a new source subpath.`).
			Args(
				dagql.Arg("path").Doc(`The path to set as the source subpath. Must be relative to the module source's source root directory.`),
			),

		// Reloads the calling client's user defaults (its .env) for the new
		// name, so it is keyed per client.
		dagql.Func("withName", s.moduleSourceWithName).
			WithInput(dagql.PerClientInput).
			Doc(`Update the module source with a new name.`).
			Args(
				dagql.Arg("name").Doc(`The name to set.`),
			),

		dagql.Func("withIncludes", s.moduleSourceWithIncludes).
			WithInput(dagql.PerClientInput).
			Doc(`Update the module source with additional include patterns for files+directories from its context that are required for building it`).
			Args(
				dagql.Arg("patterns").Doc(`The new additional include patterns.`),
			),

		casedField(withSDKField),
		legacyField(withSDKField, "withSDK"),

		dagql.Func("withEngineVersion", s.moduleSourceWithEngineVersion).
			Doc(`Upgrade the engine version of the module to the given value.`).
			Args(
				dagql.Arg("version").Doc(`The engine version to upgrade to.`),
			),

		dagql.Func("withDependencies", s.moduleSourceWithDependencies).
			Doc(`Append the provided dependencies to the module source's dependency list.`).
			Args(
				dagql.Arg("dependencies").Doc(`The dependencies to append.`),
			),

		// Resolves versions live, through the calling client's module-source
		// and Git reads, so it is keyed per client.
		dagql.NodeFunc("withUpdateDependencies", s.moduleSourceWithUpdateDependencies).
			WithInput(dagql.PerClientInput).
			Doc(`Update one or more module dependencies.`).
			Args(
				dagql.Arg("dependencies").Doc(`The dependencies to update.`),
			),

		dagql.Func("withoutDependencies", s.moduleSourceWithoutDependencies).
			Doc(`Remove the provided dependencies from the module source's dependency list.`).
			Args(
				dagql.Arg("dependencies").Doc(`The dependencies to remove.`),
			),

		dagql.Func("withBlueprint", s.moduleSourceWithBlueprint).
			Doc(`Set a blueprint for the module source.`).
			Deprecated("Legacy dagger.json field. Generic module loading no longer honors it; use workspace modules in `dagger.toml` instead.").
			Args(
				dagql.Arg("blueprint").Doc(`The blueprint module to set.`),
			),

		dagql.Func("withToolchains", s.moduleSourceWithToolchains).
			Doc(`Add toolchains to the module source.`).
			Deprecated("Legacy dagger.json field. Generic module loading no longer honors it; use workspace modules in `dagger.toml` instead.").
			Args(
				dagql.Arg("toolchains").Doc(`The toolchain modules to add.`),
			),

		// Resolves versions live, through the calling client's module-source
		// and Git reads, so it is keyed per client.
		dagql.NodeFunc("withUpdateToolchains", s.moduleSourceWithUpdateToolchains).
			WithInput(dagql.PerClientInput).
			Doc(`Update one or more toolchains.`).
			Deprecated("Legacy dagger.json field. Generic module loading no longer honors it; use workspace modules in `dagger.toml` instead.").
			Args(
				dagql.Arg("toolchains").Doc(`The toolchains to update.`),
			),

		dagql.Func("withoutToolchains", s.moduleSourceWithoutToolchains).
			Doc(`Remove the provided toolchains from the module source.`).
			Deprecated("Legacy dagger.json field. Generic module loading no longer honors it; use workspace modules in `dagger.toml` instead.").
			Args(
				dagql.Arg("toolchains").Doc(`The toolchains to remove.`),
			),

		// Resolves versions live, through the calling client's module-source
		// and Git reads, so it is keyed per client.
		dagql.NodeFunc("withUpdateBlueprint", s.moduleSourceWithUpdateBlueprint).
			WithInput(dagql.PerClientInput).
			Doc(`Update the blueprint module to the latest version.`).
			Deprecated("Legacy dagger.json field. Generic module loading no longer honors it; use workspace modules in `dagger.toml` instead."),

		dagql.Func("withoutBlueprint", s.moduleSourceWithoutBlueprint).
			Doc(`Remove the current blueprint from the module source.`).
			Deprecated("Legacy dagger.json field. Generic module loading no longer honors it; use workspace modules in `dagger.toml` instead."),

		dagql.Func("withExperimentalFeatures", s.moduleSourceWithExperimentalFeatures).
			Doc(`Enable the experimental features for the module source.`).
			Args(
				dagql.Arg("features").Doc(`The experimental features to enable.`),
			),

		dagql.Func("withoutExperimentalFeatures", s.moduleSourceWithoutExperimentalFeatures).
			Doc(`Disable experimental features for the module source.`).
			Args(
				dagql.Arg("features").Doc(`The experimental features to disable.`),
			),

		dagql.NodeFunc("generatedContextDirectory", s.moduleSourceGeneratedContextDirectory).
			Doc(`The generated files and directories made on top of the module source's context directory.`),

		dagql.NodeFunc("updatedConfigDirectory", s.moduleSourceUpdatedConfigDirectory).
			View(AfterVersion("v1.0.0-0")).
			Doc(`The module's dagger.json with any in-memory edits from with* APIs applied, as a diff relative to the source's context directory.`,
				`Unlike generatedContextDirectory, this does not run codegen and does not validate the engine version against the running engine, so it can be used to declare an engine requirement newer than the running engine. Loading or serving such a module still fails at moduleSource.asModule.`),

		dagql.NodeFunc("generatedContextChangeset", s.moduleSourceGeneratedContextChangeset).
			Doc(`The generated files and directories made on top of the module source's context directory, returned as a Changeset.`),

		dagql.NodeFunc("generate", s.moduleSourceGenerate).
			View(AfterVersion("v1.0.0-0")).
			Doc(`Return the supplied workspace with this module's generated context applied.`,
				`The workspace change baseline is preserved, so a later Workspace.changes call includes this generation together with any other edits made by the caller.`).
			Args(
				dagql.Arg("workspace").Doc(`The workspace to apply generated files to.`),
			),

		dagql.Func("asString", s.moduleSourceAsString).
			Doc(`A human readable ref string representation of this module source.`),

		dagql.Func("pin", s.moduleSourcePin).
			Doc(`The pinned version of this module source.`),

		dagql.Func("localContextDirectoryPath", s.moduleSourceLocalContextDirectoryPath).
			Doc(`The full absolute path to the context directory on the caller's host filesystem that this module source is loaded from. Only valid for local module sources.`),

		// Keyed by its receiver, which is keyed by its content when it has
		// one (identifiedModuleSourceResult), so equal sources share one
		// loaded module across clients, sessions and engines.
		dagql.NodeFuncWithDynamicInputs("asModule", s.moduleSourceAsModule, s.moduleSourceAsModuleCacheKey).
			WithInput(eagerRuntimeInput).
			Doc(`Load the source as a module. If this is a local source, the parent directory must have been provided during module source creation`),
		dagql.Func("_withModuleDefaults", s.moduleSourceWithModuleDefaults).
			Doc(`The module source, for a client generated with the given signed module defaults.`),
		dagql.NodeFunc("_implementationScoped", s.moduleSourceImplementationScoped).
			Doc(`The module source scoped to implementation identity only, i.e. source code and dependency content rather than client-specific provenance.`),
		moduleDefinitionField(s.moduleSourceModuleDefinition),
		moduleTypesDefinitionField(s.moduleSourceModuleTypesDefinition),
		moduleNamespacedDefinitionField(s.moduleSourceNamespacedDefinition),
		casedField(introspectionSchemaJSONField),
		legacyField(introspectionSchemaJSONField, "introspectionSchemaJSON"),
		casedField(clientSchemaIntrospectionJSONField("introspectionSchemaJson")),
		legacyField(clientSchemaIntrospectionJSONField("introspectionSchemaJSON"), "clientSchemaIntrospectionJSON"),

		dagql.NodeFunc("directory", s.moduleSourceDirectory).
			Doc(`The directory containing the module configuration and source code (source code may be in a subdir).`).
			Args(
				dagql.Arg(`path`).Doc(`A subpath from the source directory to select.`),
			),

		dagql.Func("cloneRef", s.moduleSourceCloneRef).
			Doc(`The ref to clone the root of the git repo from. Only valid for git sources.`),

		casedField(htmlURLField),
		legacyField(htmlURLField, "htmlURL"),

		casedField(htmlRepoURLField),
		legacyField(htmlRepoURLField, "htmlRepoURL"),

		dagql.Func("version", s.moduleSourceVersion).
			Doc(`The specified version of the git repo this source points to.`),

		dagql.Func("commit", s.moduleSourceCommit).
			Doc(`The resolved commit of the git repo this source points to.`),

		dagql.Func("repoRootPath", s.moduleSourceRepoRootPath).
			Doc(`The import path corresponding to the root of the git repo this source points to. Only valid for git sources.`),

		dagql.Func("cloneURL", s.moduleSourceCloneURL).
			View(BeforeVersion("v0.13.0")).
			Doc(`The URL to clone the root of the git repo from`).
			Deprecated("Use `cloneRef` instead. `cloneRef` supports both URL-style and SCP-like SSH references"),

		// Resolves the generator's module through the calling client's
		// module-source and Git reads, so it is keyed per client.
		dagql.Func("withClient", s.moduleSourceWithClient).
			WithInput(dagql.PerClientInput).
			Doc(`Update the module source with a new client to generate.`).
			Args(
				dagql.Arg("generator").Doc(`The generator to use`),
				dagql.Arg("outputDir").Doc(`The output directory for the generated client.`),
			),

		// Resolves the generator's module through the calling client's
		// module-source and Git reads, so it is keyed per client.
		dagql.Func("withUpdatedClients", s.moduleSourceWithUpdatedClients).
			WithInput(dagql.PerClientInput).
			Doc(`Update one or more clients.`).
			Args(
				dagql.Arg("clients").Doc(`The clients to update`),
			),

		dagql.Func("withoutClient", s.moduleSourceWithoutClient).
			Doc(`Remove a client from the module source.`).
			Args(
				dagql.Arg("path").Doc(`The path of the client to remove.`),
			),
	})).Install(dag)

	dagql.Fields[*core.SDKConfig]{}.Install(dag)
	dagql.Fields[*modules.ModuleConfigClient]{}.Install(dag)

	dagql.Fields[*core.GeneratedCode]{
		casedField(withVCSGeneratedPathsField),
		legacyField(withVCSGeneratedPathsField, "withVCSGeneratedPaths"),
		casedField(withVCSIgnoredPathsField),
		legacyField(withVCSIgnoredPathsField, "withVCSIgnoredPaths"),
	}.Install(dag)

	s.installModuleNaming(dag)
}

type moduleSourceArgs struct {
	// avoiding name "ref" due to that being a reserved word in some SDKs (e.g. Rust)
	RefString      string
	Version        string `default:""`
	RefPin         string `default:""`
	DisableFindUp  bool   `default:"false"`
	AllowNotExists bool   `default:"false"`
	RequireKind    dagql.Optional[core.ModuleSourceKind]

	PinOverridesVersion bool `internal:"true" default:"false"`
}

func (s *moduleSourceSchema) moduleSource(
	ctx context.Context,
	query dagql.ObjectResult[*core.Query],
	args moduleSourceArgs,
) (inst dagql.Result[*core.ModuleSource], err error) {
	bk, err := query.Self().Engine(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get engine client: %w", err)
	}
	var parsedRef *core.ParsedRefString
	if args.RequireKind.Valid && args.RequireKind.Value == core.ModuleSourceKindGit {
		// An explicitly requested Git source must not become a local source
		// because a directory exists or its remote endpoint cannot be reached.
		ref, err := core.ResolveDaggerGetRedirect(ctx, args.RefString)
		if err != nil {
			return inst, err
		}
		gitRef, err := core.ParseGitRefString(ctx, ref)
		if err != nil {
			return inst, err
		}
		parsedRef = &core.ParsedRefString{Kind: core.ModuleSourceKindGit, Git: &gitRef}
	} else {
		parsedRef, err = core.ParseRefString(ctx, core.NewCallerStatFS(bk), args.RefString, args.RefPin)
	}
	if err != nil {
		return inst, err
	}
	if args.Version != "" {
		if parsedRef.Kind != core.ModuleSourceKindGit {
			return inst, errors.New("version query requires a Git module source")
		}
		if err := parsedRef.Git.SetVersion(args.Version); err != nil {
			return inst, err
		}
	}

	if args.RequireKind.Valid && parsedRef.Kind != args.RequireKind.Value {
		return inst, fmt.Errorf("module source %q kind must be %q, got %q", args.RefString, args.RequireKind.Value.HumanString(), parsedRef.Kind.HumanString())
	}

	switch parsedRef.Kind {
	case core.ModuleSourceKindLocal:
		inst, err = s.localModuleSource(ctx, query, bk, parsedRef.Local.ModPath, !args.DisableFindUp, args.AllowNotExists)
		if err != nil {
			return inst, err
		}
	case core.ModuleSourceKindGit:
		parsedRef.Git.PinOverridesVersion = args.PinOverridesVersion
		inst, err = s.gitModuleSource(ctx, query, parsedRef.Git, args.RefPin, !args.DisableFindUp, args.AllowNotExists)
		if err != nil {
			return inst, fmt.Errorf("resolve remote module %q: %w", gitref.DisplayRef(args.RefString), err)
		}
	default:
		return inst, fmt.Errorf("unknown module source kind: %s", parsedRef.Kind)
	}

	inst.Self().OriginalRefString = args.RefString

	return inst, nil
}

func findUpModuleConfig(ctx context.Context, statFS core.StatFS, start string) (dir string, filename string, found bool, err error) {
	names := make(map[string]struct{}, len(modules.ConfigFilenames()))
	for _, filename := range modules.ConfigFilenames() {
		names[filename] = struct{}{}
	}
	foundPaths, err := core.Host{}.FindUpAll(ctx, statFS, start, names)
	if err != nil {
		return "", "", false, err
	}
	dir, filename, found = selectFoundModuleConfig(foundPaths)
	return dir, filename, found, nil
}

func selectFoundModuleConfig(foundPaths map[string]string) (dir string, filename string, found bool) {
	for _, candidate := range modules.ConfigFilenames() {
		candidateDir, ok := foundPaths[candidate]
		if !ok {
			continue
		}
		if !found || moduleConfigDirDepth(candidateDir) > moduleConfigDirDepth(dir) {
			dir, filename, found = candidateDir, candidate, true
		}
	}
	return dir, filename, found
}

func moduleConfigDirDepth(dir string) int {
	clean := filepath.Clean(dir)
	if clean == "." || clean == string(filepath.Separator) {
		return 0
	}
	return strings.Count(filepath.ToSlash(clean), "/") + 1
}

func moduleConfigInDir(ctx context.Context, statFS core.StatFS, dir string) (filename string, found bool, err error) {
	for _, filename := range modules.ConfigFilenames() {
		_, exists, err := core.StatFSExists(ctx, statFS, filepath.Join(dir, filename))
		if err != nil {
			return "", false, err
		}
		if exists {
			return filename, true, nil
		}
	}
	return "", false, nil
}

// workspaceModuleSourceByName resolves name as a module installed in the
// workspace config (dagger.toml) of the workspace detected from the caller's
// cwd. Returns found=false when there is no workspace config or no module
// with that name.
func (s *moduleSourceSchema) workspaceModuleSourceByName(
	ctx context.Context,
	query dagql.ObjectResult[*core.Query],
	bk *engineutil.Client,
	name string,
	allowNotExists bool,
) (inst dagql.Result[*core.ModuleSource], found bool, err error) {
	cwd, err := bk.AbsPath(ctx, ".")
	if err != nil {
		return inst, false, fmt.Errorf("failed to get cwd: %w", err)
	}
	statFS := core.NewCallerStatFS(bk)
	ws, err := workspace.Detect(ctx, func(ctx context.Context, path string) (string, bool, error) {
		return core.StatFSExists(ctx, statFS, path)
	}, cwd)
	if err != nil {
		return inst, false, fmt.Errorf("failed to detect workspace: %w", err)
	}
	if ws == nil || ws.ConfigFile == "" {
		return inst, false, nil
	}
	configPath := filepath.Join(ws.Root, ws.ConfigFile)
	contents, err := bk.ReadCallerHostFile(ctx, configPath)
	if err != nil {
		return inst, false, fmt.Errorf("failed to read workspace config file: %w", err)
	}
	cfg, err := workspace.ParseConfigAt(ctx, contents, filepath.Dir(ws.ConfigFile))
	if err != nil {
		return inst, false, fmt.Errorf("failed to parse workspace config: %w", err)
	}
	// This path reads dagger.toml directly rather than through the Workspace
	// object, so it has to apply the includes itself; without it a module an
	// included config contributes would not resolve by name.
	includeSource := core.IncludeSource{}
	explicitKeys := map[string]bool{}
	if len(cfg.Include) > 0 {
		dag, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, false, err
		}
		includeSource = core.IncludeSource{
			Dag:       dag,
			ConfigDir: filepath.Dir(ws.ConfigFile),
			ReadWorkspaceFile: func(ctx context.Context, wsPath string) ([]byte, error) {
				return bk.ReadCallerHostFile(ctx, filepath.Join(ws.Root, wsPath))
			},
		}
		explicitKeys, err = workspace.ExplicitConfigKeys(contents)
		if err != nil {
			return inst, false, fmt.Errorf("failed to parse workspace config: %w", err)
		}
	}
	cfg, err = core.ApplyIncludes(ctx, includeSource, cfg, explicitKeys, nil)
	if err != nil {
		return inst, false, err
	}
	entry, ok := cfg.Modules[name]
	if !ok || entry.Source == "" {
		return inst, false, nil
	}
	if filepath.IsAbs(entry.Source) {
		return inst, false, fmt.Errorf("workspace module %q source path %q is absolute", name, entry.Source)
	}

	source := workspace.ResolveModuleEntrySource(filepath.Dir(configPath), entry.Source)
	parsedRef, err := core.ParseRefString(ctx, statFS, source, entry.Pin)
	if err != nil {
		return inst, false, fmt.Errorf("failed to parse workspace module ref string: %w", err)
	}
	switch parsedRef.Kind {
	case core.ModuleSourceKindLocal:
		inst, err = s.localModuleSource(ctx, query, bk, source, false, allowNotExists)
		return inst, true, err
	case core.ModuleSourceKindGit:
		inst, err = s.gitModuleSource(ctx, query, parsedRef.Git, entry.Pin, false, false)
		return inst, true, err
	default:
		return inst, false, fmt.Errorf("unsupported workspace module %q source kind %q", name, parsedRef.Kind)
	}
}

//nolint:gocyclo
func (s *moduleSourceSchema) localModuleSource(
	ctx context.Context,
	query dagql.ObjectResult[*core.Query],
	bk *engineutil.Client,

	// localPath is the path the user provided to load the module, it may be relative or absolute and
	// may point to either the directory containing a module config file or any subdirectory in the
	// filetree under the directory containing that module config file.
	// When findUp is enabled, it can also be a name of a dependency in the default module config found-up from the cwd.
	localPath string,

	// whether to search up the directory tree for a module config file. additionally, when enabled if a module config is found-up
	// and localPath is a named dependency in that module config, the returned source will be for that dependency.
	doFindUp bool,

	// if true, tolerate the localPath not existing on the filesystem (for dagger init on directories that don't exist yet)
	allowNotExists bool,
) (inst dagql.Result[*core.ModuleSource], err error) {
	if localPath == "" {
		localPath = "."
	}

	// figure out the absolute path to the local module source
	var localAbsPath string

	// first, check if the local path exists outright
	stat, err := bk.StatCallerHostPath(ctx, localPath, true)
	switch {
	case err == nil:
		localAbsPath = stat.Path
	case status.Code(err) == codes.NotFound:
		// tolerate for now, we may not be enforcing it's existence and/or may find it as named dep in a find-up
	default:
		return inst, fmt.Errorf("failed to stat local path: %w", err)
	}

	// if localPath doesn't exist and find-up is enabled, check if it's a named dep in the default module config
	if localAbsPath == "" && doFindUp {
		cwd, err := bk.AbsPath(ctx, ".")
		if err != nil {
			return inst, fmt.Errorf("failed to get cwd: %w", err)
		}
		defaultFindUpSourceRootDir, defaultConfigFilename, defaultFindUpExists, err := findUpModuleConfig(ctx, core.NewCallerStatFS(bk), cwd)
		if err != nil {
			return inst, fmt.Errorf("failed to find up root: %w", err)
		}
		if defaultFindUpExists {
			configPath := filepath.Join(defaultFindUpSourceRootDir, defaultConfigFilename)
			contents, err := bk.ReadCallerHostFile(ctx, configPath)
			if err != nil {
				return inst, fmt.Errorf("failed to read module config file: %w", err)
			}
			modCfg, err := modules.ParseModuleConfigForFilename(contents, defaultConfigFilename)
			if err != nil {
				return inst, fmt.Errorf("failed to parse module config: %w", err)
			}
			if modCfg.NativeManifest {
				dangConfigPath := filepath.Join(defaultFindUpSourceRootDir, dangv2.ConfigFilename)
				dangConfig, err := bk.ReadCallerHostFile(ctx, dangConfigPath)
				if err != nil {
					return inst, fmt.Errorf("failed to read %s: %w", dangConfigPath, err)
				}
				modCfg.Dependencies, _, err = dangv2.NativeModuleDependencies(dangConfigPath, dangConfig)
				if err != nil {
					return inst, err
				}
			}
			entrypointDeps, err := entrypointDangDependenciesFrom(modCfg.Entrypoint,
				func(p string) (bool, error) {
					_, found, err := core.NewCallerStatFS(bk).Exists(ctx, filepath.Join(defaultFindUpSourceRootDir, p))
					return found, err
				},
				func(p string) ([]byte, error) {
					return bk.ReadCallerHostFile(ctx, filepath.Join(defaultFindUpSourceRootDir, p))
				})
			if err != nil {
				return inst, err
			}
			modCfg.Dependencies = append(modCfg.Dependencies, entrypointDeps...)

			namedDep, ok := modCfg.DependencyByName(localPath)
			if ok {
				// found a dep in the default module config with the name localPath, load it and return it
				parsedRef, err := core.ParseRefString(
					ctx,
					core.StatFSFunc(func(ctx context.Context, path string) (string, *core.Stat, error) {
						path = filepath.Join(defaultFindUpSourceRootDir, path)
						return core.NewCallerStatFS(bk).Stat(ctx, path)
					}),
					namedDep.Source,
					namedDep.Pin,
				)
				if err != nil {
					return inst, fmt.Errorf("failed to parse named dep ref string: %w", err)
				}
				switch parsedRef.Kind {
				case core.ModuleSourceKindLocal:
					if filepath.IsAbs(namedDep.Source) {
						return inst, fmt.Errorf("local module dep source path %q is absolute", namedDep.Source)
					}
					depModPath := filepath.Join(defaultFindUpSourceRootDir, namedDep.Source)
					return s.localModuleSource(ctx, query, bk, depModPath, false, allowNotExists)
				case core.ModuleSourceKindGit:
					return s.gitModuleSource(ctx, query, parsedRef.Git, namedDep.Pin, false, false)
				}
			}
		}

		// similarly, check if it's the name of a module installed in the workspace
		// config (dagger.toml) found-up from the cwd
		inst, found, err := s.workspaceModuleSourceByName(ctx, query, bk, localPath, allowNotExists)
		if err != nil {
			return inst, err
		}
		if found {
			return inst, nil
		}
	}

	switch {
	case localAbsPath != "":
		// we found it
	case allowNotExists:
		// we never found it, but we're told to tolerate that, just resolve the abs path
		localAbsPath, err = bk.AbsPath(ctx, localPath)
		if err != nil {
			return inst, fmt.Errorf("failed to get absolute path: %w", err)
		}
	default:
		return inst, fmt.Errorf("local path %q does not exist", localPath)
	}

	// We always find-up the context dir. When doFindUp is true, we also try a find-up for the source root.
	const dotGit = ".git"
	findUpNames := map[string]struct{}{dotGit: {}}
	for _, filename := range modules.ConfigFilenames() {
		findUpNames[filename] = struct{}{}
	}
	foundPaths, err := core.Host{}.FindUpAll(ctx, core.NewCallerStatFS(bk), localAbsPath, findUpNames)
	if err != nil {
		return inst, fmt.Errorf("failed to find up source root and context: %w", err)
	}
	contextDirPath, dotGitFound := foundPaths[dotGit]
	sourceRootPath, configFilename, daggerCfgFound := selectFoundModuleConfig(foundPaths)

	switch {
	case doFindUp && daggerCfgFound:
		// we found-up the dagger config, nothing to do

	case doFindUp && !daggerCfgFound:
		// default the local path as the source root if nothing found-up
		sourceRootPath = localAbsPath

	default:
		// we weren't trying to find-up the source root, so we always set the source root to the local path
		daggerCfgFound = sourceRootPath == localAbsPath // config was found if-and-only-if it was in the localAbsPath dir
		if !daggerCfgFound {
			configFilename = ""
		}
		sourceRootPath = localAbsPath
	}

	if !dotGitFound {
		// in all cases, if there's no .git found, default the context dir to the source root
		contextDirPath = sourceRootPath
	}

	sourceRootRelPath, err := pathutil.LexicalRelativePath(contextDirPath, sourceRootPath)
	if err != nil {
		return inst, fmt.Errorf("failed to get relative path from context to source root: %w", err)
	}
	if !filepath.IsLocal(sourceRootRelPath) {
		return inst, fmt.Errorf("source root path %q escapes context %q", sourceRootRelPath, contextDirPath)
	}

	originalRelPath, err := pathutil.LexicalRelativePath(contextDirPath, localAbsPath)
	if err != nil {
		return inst, fmt.Errorf("failed to get relative path from context to original path: %w", err)
	}
	if configFilename == "" {
		configFilename = modules.Filename
	}
	clientMD, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return inst, err
	}

	localSrc := &core.ModuleSource{
		ConfigExists:      daggerCfgFound,
		ConfigFilename:    configFilename,
		SourceRootSubpath: sourceRootRelPath,
		OriginalSubpath:   originalRelPath,
		Kind:              core.ModuleSourceKindLocal,
		Local: &core.LocalModuleSource{
			ContextDirectoryPath: contextDirPath,
			ClientID:             clientMD.ClientID,
		},
	}

	dag, err := query.Self().Server.Server(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	if !daggerCfgFound {
		localSrc.ContextDirectory, err = emptyContextDirectory(ctx, dag, localSrc.SourceRootSubpath)
		if err != nil {
			return inst, err
		}
	} else if err := s.loadConfiguredModuleSource(ctx, localSrc); err != nil {
		return inst, fmt.Errorf("load local module source: %w", err)
	}

	if !daggerCfgFound {
		if err := localSrc.LoadUserDefaults(ctx); err != nil {
			return inst, fmt.Errorf("load user defaults: %w", err)
		}
	}
	localSrc.LoadDeclaredGitClients(ctx)

	return dagql.NewResultForCurrentCall(ctx, localSrc)
}

// findGitModuleConfig locates the dagger config file for a git module source,
// mutating gitSrc's ConfigFilename and SourceRootSubpath as needed. It returns
// the path to the config file within the context directory and whether one was
// found. When no config is found and allowNotExists is true it returns
// ("", false, nil); otherwise a missing config is an error.
func (s *moduleSourceSchema) findGitModuleConfig(
	ctx context.Context,
	gitSrc *core.ModuleSource,
	doFindUp bool,
	allowNotExists bool,
) (configPath string, configFound bool, err error) {
	statFS := &core.DirectoryStatFS{Dir: gitSrc.ContextDirectory}

	if !doFindUp {
		configFilename, found, err := moduleConfigInDir(ctx, statFS, filepath.Join("/", gitSrc.SourceRootSubpath))
		if err != nil {
			return "", false, fmt.Errorf("failed to find module config: %w", err)
		}
		if !found {
			if !allowNotExists {
				return "", false, fmt.Errorf("git module source %q does not contain a dagger config file", gitSrc.AsString())
			}
			return "", false, nil
		}
		gitSrc.ConfigFilename = configFilename
		return filepath.Join(gitSrc.SourceRootSubpath, configFilename), true, nil
	}

	// first validate the given path exists at all, otherwise weird things like
	// `dagger -m github.com/dagger/dagger/not/a/real/dir` can succeed because
	// they find-up to a real module config file
	if gitSrc.SourceRootSubpath != "" {
		if _, exists, err := core.StatFSExists(ctx, statFS, gitSrc.SourceRootSubpath); err != nil {
			return "", false, fmt.Errorf("failed to stat git module source: %w", err)
		} else if !exists {
			return "", false, fmt.Errorf("path %q does not exist in git repo", gitSrc.SourceRootSubpath)
		}
	}

	configDir, configFilename, found, err := findUpModuleConfig(ctx, statFS, filepath.Join("/", gitSrc.SourceRootSubpath))
	if err != nil {
		return "", false, fmt.Errorf("failed to find-up module config: %w", err)
	}
	if !found {
		if !allowNotExists {
			return "", false, fmt.Errorf("git module source %q does not contain a dagger config file", gitSrc.AsString())
		}
		return "", false, nil
	}
	gitSrc.ConfigFilename = configFilename
	gitSrc.SourceRootSubpath = strings.TrimPrefix(configDir, "/")
	return filepath.Join(configDir, configFilename), true, nil
}

func (s *moduleSourceSchema) gitModuleSource(
	ctx context.Context,
	query dagql.ObjectResult[*core.Query],
	parsed *core.ParsedGitRefString,
	refPin string,
	// whether to search up the directory tree for a module config file
	doFindUp bool,
	// whether to tolerate a git ref that has no dagger config file, returning a
	// context-only source (ConfigExists=false) instead of erroring. Used when
	// the ref is needed only as a +defaultPath context directory, e.g. a
	// migrated workspace root that is a Workspace (dagger.toml), not a Module
	// (dagger.json). Mirrors localModuleSource's allowNotExists behavior.
	allowNotExists bool,
) (inst dagql.Result[*core.ModuleSource], err error) {
	dag, err := query.Self().Server.Server(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	gitRef, err := parsed.GitRef(ctx, dag, refPin)
	if err != nil {
		return inst, fmt.Errorf("failed to resolve git src: %w", err)
	}
	versionQuery := ""
	if parsed.Selector == gitref.ModuleVersionSelector && core.Supports(ctx, workspace.VersionQueriesVersion) && core.IsReleaseVersionQuery(parsed.ModVersion) {
		versionQuery = parsed.ModVersion
	}

	gitSrc := &core.ModuleSource{
		ConfigExists:   true, // we can't load uninitialized git modules, we'll error out later if it's not there
		ConfigFilename: modules.Filename,
		Kind:           core.ModuleSourceKindGit,
		Git: &core.GitModuleSource{
			HTMLRepoURL:      parsed.RepoRoot.Repo,
			RepoRootPath:     parsed.RepoRoot.Root,
			Version:          cmp.Or(gitRef.Self().Ref.ShortName(), gitRef.Self().Ref.SHA),
			VersionQuery:     versionQuery,
			Selector:         parsed.Selector,
			Commit:           gitRef.Self().Ref.SHA,
			Ref:              gitRef.Self().Ref.Name,
			CloneRef:         parsed.SourceCloneRef,
			ResolvedCloneRef: gitRef.Self().Repo.Self().URL.Value.String(),
		},
	}

	// TODO:(sipsma) support sparse loading of git repos similar to how local dirs are loaded.
	// Related: https://github.com/dagger/dagger/issues/6292
	err = dag.Select(ctx, gitRef, &gitSrc.ContextDirectory,
		dagql.Selector{Field: "tree"},
	)
	if err != nil {
		return inst, fmt.Errorf("failed to load git dir: %w", err)
	}
	gitSrc.Git.UnfilteredContextDir = gitSrc.ContextDirectory

	gitSrc.SourceRootSubpath = strings.TrimPrefix(parsed.RepoRootSubdir, "/")
	gitSrc.OriginalSubpath = gitSrc.SourceRootSubpath

	_, configFound, err := s.findGitModuleConfig(ctx, gitSrc, doFindUp, allowNotExists)
	if err != nil {
		return inst, err
	}
	if gitSrc.SourceRootSubpath == "" {
		gitSrc.SourceRootSubpath = "."
	}

	gitSrc.Git.Symbolic = gitSrc.Git.CloneRef
	if gitSrc.SourceRootSubpath != "." {
		gitSrc.Git.Symbolic += "/" + gitSrc.SourceRootSubpath
	}

	gitSrc.Git.HTMLURL, err = gitSrc.Git.Link(gitSrc.SourceRootSubpath, -1, -1)
	if err != nil {
		return inst, fmt.Errorf("failed to get git module source HTML URL: %w", err)
	}

	if !configFound {
		// The git ref has no dagger config file and the caller tolerates that
		// (allowNotExists). It is being loaded purely as a +defaultPath context
		// directory, so return a context-only source: the full git tree is
		// already loaded into ContextDirectory/UnfilteredContextDir above, and
		// LoadContext{Dir,File,Git} only need that plus SourceRootSubpath. Skip
		// module config parsing, SDK loading, and dependency resolution.
		gitSrc.ConfigExists = false
		inst, err = dagql.NewResultForCurrentCall(ctx, gitSrc)
		if err != nil {
			return inst, fmt.Errorf("failed to create instance: %w", err)
		}
		return inst, nil
	}

	if err := s.loadConfiguredModuleSource(ctx, gitSrc); err != nil {
		return inst, fmt.Errorf("load Git module source: %w", err)
	}

	inst, err = dagql.NewResultForCurrentCall(ctx, gitSrc)
	if err != nil {
		return inst, fmt.Errorf("failed to create instance: %w", err)
	}

	return inst, nil
}

// emptyContextDirectory is the context of a source with no dagger config
// file: an empty dir at the source root, so the context dir digest
// incorporates that path.
func emptyContextDirectory(ctx context.Context, dag *dagql.Server, sourceRootSubpath string) (dagql.ObjectResult[*core.Directory], error) {
	var contextDir dagql.ObjectResult[*core.Directory]
	var srcRootDir dagql.ObjectResult[*core.Directory]
	if err := dag.Select(ctx, dag.Root(), &srcRootDir, dagql.Selector{Field: "directory"}); err != nil {
		return contextDir, fmt.Errorf("failed to create empty directory for source root subpath: %w", err)
	}
	srcRootDirID, err := srcRootDir.ID()
	if err != nil {
		return contextDir, fmt.Errorf("failed to get empty directory ID for source root subpath: %w", err)
	}
	err = dag.Select(ctx, dag.Root(), &contextDir,
		dagql.Selector{Field: "directory"},
		dagql.Selector{
			Field: "withDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(sourceRootSubpath)},
				{Name: "source", Value: dagql.NewID[*core.Directory](srcRootDirID)},
			},
		},
	)
	return contextDir, err
}

type directoryAsModuleArgs struct {
	SourceRootPath string `default:"."`
}

type directoryAsModuleSourceArgs struct {
	SourceRootPath string `default:"."`

	// Workspace retains source lineage for a workspace module loaded from a
	// materialized directory (including an overlay). It is explicit in the
	// selector so source identity and dependency loading survive recipe replay.
	Workspace dagql.Optional[dagql.ID[*core.Workspace]] `internal:"true"`

	// AllowNotExists tolerates a directory holding no dagger config file at
	// the source root, returning a context-only source (ConfigExists=false)
	// instead of erroring. Used when the directory is needed purely as a
	// +defaultPath context, e.g. a value workspace root that is a Workspace
	// (dagger.toml), not a Module (dagger.json). Mirrors the tolerance local
	// and git module sources already have.
	AllowNotExists bool `internal:"true" default:"false"`

	// OriginRoot is set when a module loads this directory from its own tree;
	// see core.DirModuleSource.OriginRoot.
	OriginRoot dagql.Optional[dagql.String] `internal:"true"`

	// OriginHostPath is set when a module loads this directory from its own
	// tree on the host; see core.DirModuleSource.OriginHostPath.
	OriginHostPath string `internal:"true" default:""`

	// OriginGit is set when a git module loads this directory from its own
	// tree; see core.DirModuleSource.OriginGit.
	OriginGit dagql.Optional[dagql.ID[*core.GitRepository]] `internal:"true"`
}

func (s *moduleSourceSchema) directoryAsModule(
	ctx context.Context,
	contextDir dagql.ObjectResult[*core.Directory],
	args directoryAsModuleArgs,
) (inst dagql.Result[*core.Module], err error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	err = dag.Select(ctx, contextDir, &inst,
		dagql.Selector{
			Field: "asModuleSource",
			Args: []dagql.NamedInput{
				{Name: "sourceRootPath", Value: dagql.String(args.SourceRootPath)},
			},
		},
		dagql.Selector{
			Field: "asModule",
		},
	)
	return inst, err
}

func (s *moduleSourceSchema) directoryAsModuleSource(
	ctx context.Context,
	contextDir dagql.ObjectResult[*core.Directory],
	args directoryAsModuleSourceArgs,
) (inst dagql.Result[*core.ModuleSource], err error) {
	sourceRootSubpath := args.SourceRootPath
	if sourceRootSubpath == "" {
		sourceRootSubpath = "."
	}

	dirSrc := &core.ModuleSource{
		ConfigExists:      true, // we can't load uninitialized dir modules, we'll error out later if it's not there
		ConfigFilename:    modules.Filename,
		SourceRootSubpath: sourceRootSubpath,
		ContextDirectory:  contextDir,
		Kind:              core.ModuleSourceKindDir,
		DirSrc: &core.DirModuleSource{
			OriginalContextDir:        contextDir,
			OriginalSourceRootSubpath: args.SourceRootPath,
		},
	}
	if args.OriginRoot.Valid {
		root := args.OriginRoot.Value.String()
		dirSrc.DirSrc.OriginRoot = &root
	}
	dirSrc.DirSrc.OriginHostPath = args.OriginHostPath
	if args.OriginGit.Valid {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, err
		}
		dirSrc.DirSrc.OriginGit, err = args.OriginGit.Value.Load(ctx, srv)
		if err != nil {
			return inst, fmt.Errorf("load module source origin git: %w", err)
		}
	}
	if args.Workspace.Valid {
		srv, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, err
		}
		dirSrc.Workspace, err = args.Workspace.Value.Load(ctx, srv)
		if err != nil {
			return inst, fmt.Errorf("load module source workspace: %w", err)
		}
	}
	if dirSrc.SourceRootSubpath == "" {
		dirSrc.SourceRootSubpath = "."
	}

	configFilename, found, err := moduleConfigInDir(ctx, &core.DirectoryStatFS{Dir: contextDir}, filepath.Join("/", dirSrc.SourceRootSubpath))
	if err != nil {
		return inst, fmt.Errorf("failed to find dir module config: %w", err)
	}
	if !found {
		if err := rejectGitignoredModulePaths(ctx, contextDir, dirSrc.SourceRootSubpath); err != nil {
			return inst, err
		}

		if !args.AllowNotExists {
			return inst, fmt.Errorf("dir module source does not contain a dagger config file")
		}
		dirSrc.ConfigExists = false
		return dagql.NewResultForCurrentCall(ctx, dirSrc)
	}
	dirSrc.ConfigFilename = configFilename
	if err := s.loadConfiguredModuleSource(ctx, dirSrc); err != nil {
		return inst, fmt.Errorf("load directory module source: %w", err)
	}

	inst, err = dagql.NewResultForCurrentCall(ctx, dirSrc)
	if err != nil {
		return inst, fmt.Errorf("failed to create instance: %w", err)
	}

	return inst, nil
}

// workspaceModuleSource loads a module without flattening its workspace into a
// Directory. Local and Git workspaces retain their native source kind while
// filesystem reads continue through the workspace, preserving staged changes
// and the workspace owner's host route.
func (s *moduleSourceSchema) workspaceModuleSource(
	ctx context.Context,
	workspaceResult dagql.ObjectResult[*core.Workspace],
	sourceRootPath string,
	// whether to tolerate a path with no dagger config file, returning a
	// context-only source (ConfigExists=false) instead of erroring
	allowNotExists bool,
) (inst dagql.ObjectResult[*core.ModuleSource], err error) {
	ws := workspaceResult.Self()
	if ws == nil {
		return inst, fmt.Errorf("workspace module source: workspace is required")
	}

	sourceRootPath = filepath.Clean(sourceRootPath)
	if sourceRootPath == "" {
		sourceRootPath = "."
	}
	src := &core.ModuleSource{
		ConfigExists:      true,
		ConfigFilename:    modules.Filename,
		SourceRootSubpath: sourceRootPath,
		OriginalSubpath:   sourceRootPath,
		Workspace:         workspaceResult,
	}

	switch base := ws.BaseSource().(type) {
	case *core.WorkspaceSourceClientLocal:
		src.Kind = core.ModuleSourceKindLocal
		src.Local = &core.LocalModuleSource{ContextDirectoryPath: base.HostPath}
		// A workspace's edits and mounts are not read from its client's
		// filesystem.
		_, unedited := ws.Source().(*core.WorkspaceSourceClientLocal)
		if _, mounted := ws.MountsDir(); unedited && !mounted {
			src.Local.ClientID = ws.ClientID
		}
	case *core.WorkspaceSourceGitRef:
		ref := base.Ref.Self()
		if ref == nil || ref.Repo.Self() == nil || !ref.Repo.Self().URL.Valid {
			return inst, fmt.Errorf("workspace module source: Git workspace has no repository URL")
		}
		cloneRef := ref.Repo.Self().URL.Value.String()
		repoURL, err := gitutil.ParseURL(cloneRef)
		if err != nil {
			return inst, fmt.Errorf("workspace module source repository URL: %w", err)
		}
		src.Kind = core.ModuleSourceKindGit
		src.Git = &core.GitModuleSource{
			CloneRef:         cloneRef,
			ResolvedCloneRef: cloneRef,
			HTMLRepoURL:      repoURL.HTMLURL(),
			Version:          cmp.Or(ref.Ref.ShortName(), ref.Ref.SHA),
			Commit:           ref.Ref.SHA,
			Ref:              ref.Ref.Name,
		}
		// Print this source back as repo#ref:subpath, so reloading it doesn't
		// have to rediscover where the repository ends. SCP-style refs
		// (git@host:path) have no scheme and can't use that form.
		if gitref.Scheme(cloneRef).Prefix() != "" {
			src.Git.Selector = gitref.GitRefSelector
		}
		src.Git.Symbolic = cloneRef
		if sourceRootPath != "." {
			src.Git.Symbolic += "/" + filepath.ToSlash(sourceRootPath)
		}
		src.Git.HTMLURL, err = src.Git.Link(sourceRootPath, -1, -1)
		if err != nil {
			return inst, fmt.Errorf("workspace module source URL: %w", err)
		}
		// The tree a git module was loaded from, where the modules it serves
		// and the git clients its config declares are found: the workspace's
		// own, read as its other files are.
		dag, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return inst, err
		}
		if err := dag.Select(ctx, workspaceResult, &src.Git.UnfilteredContextDir, dagql.Selector{
			Field: "directory",
			Args:  []dagql.NamedInput{{Name: "path", Value: dagql.String("/")}},
		}); err != nil {
			return inst, fmt.Errorf("workspace module source tree: %w", err)
		}
	default:
		return inst, fmt.Errorf("workspace module source: unsupported workspace backing %T", base)
	}

	configFilename, found, err := moduleConfigInDir(ctx, core.NewModuleSourceFS(nil, src), ".")
	if err != nil {
		return inst, fmt.Errorf("workspace module source %q: find module config: %w", sourceRootPath, err)
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, err
	}
	if !found {
		if !allowNotExists {
			return inst, fmt.Errorf("workspace module source %q does not contain a dagger config file", sourceRootPath)
		}
		// Loaded only as a +defaultPath context: its reads go through the
		// workspace, so skip config parsing, SDK loading and dependencies,
		// and give it the context a local source without a config gets.
		src.ConfigExists = false
		src.ContextDirectory, err = emptyContextDirectory(ctx, dag, sourceRootPath)
		if err != nil {
			return inst, err
		}
	} else {
		src.ConfigFilename = configFilename
		if err := s.loadConfiguredModuleSource(ctx, src); err != nil {
			return inst, fmt.Errorf("load workspace module source: %w", err)
		}
	}
	// A source in a Git workspace is a git source, which keeps none.
	src.LoadDeclaredGitClients(ctx)
	return dagql.NewObjectResultForCurrentCall(ctx, dag, src)
}

// set values in the given src using values read from the module config file
// provided as bytes
func (s *moduleSourceSchema) initFromModConfig(configBytes []byte, src *core.ModuleSource) error {
	// sanity checks
	if src.SourceRootSubpath == "" {
		return fmt.Errorf("source root path must be set")
	}
	if src.ConfigFilename == "" {
		src.ConfigFilename = modules.Filename
	}

	modCfg, err := modules.ParseModuleConfigForFilename(configBytes, src.ConfigFilename)
	if err != nil {
		return err
	}

	if modCfg.Blueprint != nil {
		if modCfg.SDK != nil {
			return fmt.Errorf("blueprint and sdk can't both be set")
		}
		if len(modCfg.Dependencies) != 0 {
			return fmt.Errorf("blueprint and dependencies can't both be set")
		}
		if modCfg.Source != "" {
			return fmt.Errorf("blueprint and source can't both be set")
		}
	}

	src.ModuleName = modCfg.Name
	src.ModuleOriginalName = modCfg.Name
	src.Entrypoint = modCfg.Entrypoint
	// Without a runtime, a manifest's dependencies are its entrypoint's own
	// (manifest version 2): a Go module's generated entrypoint builds the
	// module with dagger/go, which the module itself never calls.
	src.EntrypointOnlyDependencies = modCfg.Entrypoint != nil && modCfg.SDK == nil
	src.NativeManifest = modCfg.NativeManifest
	src.IncludePaths = modCfg.Include
	src.CodegenConfig = modCfg.Codegen
	src.ModuleConfigUserFields = modCfg.ModuleConfigUserFields
	src.ConfigDependencies = modCfg.Dependencies
	src.ManifestDependencies = slices.Clone(modCfg.Dependencies)
	src.ConfigBlueprint = modCfg.Blueprint
	src.ConfigToolchains = modCfg.Toolchains
	src.ConfigClients = modCfg.Clients

	engineVersion := modCfg.EngineVersion
	src.DangVersion = ""
	if modCfg.Entrypoint != nil {
		// A manifest v2 module declares its versions in the dang.toml
		// governing its entrypoint, which resolveDangVersions reads once the
		// module context is loaded. Until then it has the versions of an
		// entrypoint that declares none.
		defaults := dangv2.DefaultEntrypointVersions()
		engineVersion = defaults.Engine
		src.DangVersion = defaults.DangString()
	}
	switch engineVersion {
	case "":
		// older versions of dagger might not produce an engine version -
		// so return the version that engineVersion was introduced in
		engineVersion = engine.MinimumModuleVersion
	case modules.EngineVersionLatest:
		engineVersion = engine.Version
	}
	engineVersion = engine.NormalizeVersion(engineVersion)
	src.EngineVersion = engineVersion
	src.EngineVersionOverride = ""
	src.ConfigEngineVersion = ""
	src.DangVersionDeclared = false
	if modCfg.Entrypoint == nil {
		src.ConfigEngineVersion = engineVersion
	}
	setDefaultFunctionCaching(src, modCfg.DisableDefaultFunctionCaching)
	src.ConfigDisableDefaultFunctionCaching = nil
	if modCfg.DisableDefaultFunctionCaching != nil {
		src.ConfigDisableDefaultFunctionCaching = ptr(*modCfg.DisableDefaultFunctionCaching)
	}

	if modCfg.SDK != nil {
		src.SDK = &core.SDKConfig{
			Source:       modCfg.SDK.Source,
			Debug:        modCfg.SDK.Debug,        //nolint:staticcheck // deprecated; read for legacy JSON config compat
			Config:       modCfg.SDK.Config,       //nolint:staticcheck // deprecated; read for legacy JSON config compat
			Experimental: modCfg.SDK.Experimental, //nolint:staticcheck // deprecated; read for legacy JSON config compat
		}
	} else if modCfg.Entrypoint != nil {
		// SDK is an internal adapter for the existing module execution path. The
		// manifest contains only the entrypoint configuration.
		src.SDK = &core.SDKConfig{Source: string(modCfg.Entrypoint.Kind)}
	}
	if modCfg.Entrypoint == nil && isDangSDKModule(src) {
		// A Dang SDK module may declare its versions in the dang.toml
		// governing its source, which resolveDangVersions reads once the
		// module context is loaded. Until then it has the versions of a
		// module that declares none.
		src.DangVersion = dangv2.DefaultModuleVersions(src.EngineVersion).DangString()
	}

	var sdkSource string
	if modCfg.SDK != nil {
		sdkSource = modCfg.SDK.Source
	}
	switch {
	case sdkSource == "" && modCfg.Source != "":
		// invalid, can't have source when no sdk
		return fmt.Errorf("source path %q specified without sdk", modCfg.Source)
	case sdkSource == "":
		// skip setting source subpath when no sdk
	case sdkSource != "" && modCfg.Source == "":
		// sdk was set but source was not, it's implicitly "." and thus the source root
		src.SourceSubpath = src.SourceRootSubpath
	case sdkSource != "" && modCfg.Source != "":
		// sdk was set and source was too, get the full rel path under the context
		if filepath.IsAbs(modCfg.Source) {
			return fmt.Errorf("source path %q is absolute", modCfg.Source)
		}
		sourceSubpath := filepath.Join(src.SourceRootSubpath, modCfg.Source)
		if !filepath.IsLocal(sourceSubpath) {
			return fmt.Errorf("source path %q escapes context from source root %q", modCfg.Source, src.SourceRootSubpath)
		}
		src.SourceSubpath = sourceSubpath
	}

	// add the config file includes, rebasing them from being relative to the config file
	// to being relative to the context dir
	rebasedIncludes, err := rebasePatterns(modCfg.Include, src.SourceRootSubpath)
	if err != nil {
		return err
	}
	src.RebasedIncludePaths = append(src.RebasedIncludePaths, rebasedIncludes...)

	return nil
}

func moduleSourceConfigFilename(src *core.ModuleSource) string {
	if src != nil && src.ConfigFilename != "" {
		return src.ConfigFilename
	}
	return modules.Filename
}

// setDefaultFunctionCaching sets whether functions of src default to
// per-session caching: as explicit says, or else by src's engine version.
func setDefaultFunctionCaching(src *core.ModuleSource, explicit *bool) {
	canDefaultFuncCaching := engine.CheckVersionCompatibility(
		engine.BaseVersion(src.EngineVersion),
		engine.MinimumDefaultFunctionCachingModuleVersion,
	)
	switch {
	case explicit != nil:
		// explicit setting in the module config, use it
		src.DisableDefaultFunctionCaching = *explicit
	case canDefaultFuncCaching:
		// no explicit setting in the module config but module engine version supports it, enable function caching
		src.DisableDefaultFunctionCaching = false
	default:
		// no explicit setting in the module config and module engine version doesn't support it, disable function caching
		src.DisableDefaultFunctionCaching = true
	}
}

// isDangSDKModule reports whether src runs on the Dang SDK built into the
// engine: `sdk = "dang"` (or `[runtime] source = "dang"`), or a manifest v2
// Dang entrypoint.
func isDangSDKModule(src *core.ModuleSource) bool {
	if src.SDK == nil {
		return false
	}
	name, _, _ := strings.Cut(src.SDK.Source, "@")
	return name == sdkmeta.Dang
}

// resolveModuleSourceVersions recomputes derived state from the manifest and
// current governing dang.toml, never from the previous source's resolved values.
// Explicit API-chain overrides survive source/SDK changes; grammar and caching
// defaults follow the effective engine version after those overrides.
func (s *moduleSourceSchema) resolveModuleSourceVersions(ctx context.Context, src *core.ModuleSource) error {
	if src.Entrypoint != nil {
		src.EngineVersion = dangv2.DefaultEntrypointEngineVersion
	} else {
		if src.ConfigEngineVersion == "" {
			// Sources constructed without a manifest (and older persisted
			// sources) have only this initial fallback. Capture it once.
			src.ConfigEngineVersion = cmp.Or(src.EngineVersion, engine.MinimumModuleVersion)
		}
		src.EngineVersion = src.ConfigEngineVersion
	}
	src.DangVersion = ""
	src.DangVersionDeclared = false
	if err := s.resolveDangVersions(ctx, src); err != nil {
		return err
	}
	src.EngineVersion = cmp.Or(src.EngineVersionOverride, src.EngineVersion)
	setDefaultFunctionCaching(src, src.ConfigDisableDefaultFunctionCaching)
	return nil
}

// resolveDangVersions reads only the config governing the current source. The
// caller resets the manifest fallback first and applies caching defaults last.
func (s *moduleSourceSchema) resolveDangVersions(ctx context.Context, src *core.ModuleSource) error {
	if src.Entrypoint == nil && !isDangSDKModule(src) {
		return nil
	}

	if src.Entrypoint != nil {
		dag, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return err
		}
		configPath, contents, found, err := entrypoint.FindConfigFile(ctx, dag, src, dangv2.ConfigFilename)
		if err != nil {
			return fmt.Errorf("module %q entrypoint: find %s: %w", src.ModuleName, dangv2.ConfigFilename, err)
		}
		if !found {
			contents = nil
		}
		versions, err := dangv2.ResolveEntrypointVersions(ctx, configPath, contents)
		if err != nil {
			return fmt.Errorf("module %q entrypoint: %w", src.ModuleName, err)
		}
		src.EngineVersion = versions.Engine
		src.DangVersion = versions.DangString()
		src.DangVersionDeclared = versions.DangDeclared
		return nil
	}

	var configPath string
	var contents []byte
	if src.ContextDirectory.Self() != nil {
		var found bool
		var err error
		configPath, contents, found, err = entrypoint.FindConfigFileInContext(ctx, src.ContextDirectory, cmp.Or(src.SourceSubpath, "."), src.SourceRootSubpath, dangv2.ConfigFilename)
		if err != nil {
			return fmt.Errorf("module %q: find %s: %w", src.ModuleName, dangv2.ConfigFilename, err)
		}
		if !found {
			contents = nil
		} else if rel, err := filepath.Rel(cmp.Or(src.SourceRootSubpath, "."), configPath); err == nil {
			configPath = rel
		}
	}
	versions, err := dangv2.ResolveModuleVersionsWithOverride(ctx, configPath, contents, src.ConfigEngineVersion, src.EngineVersionOverride)
	if err != nil {
		return fmt.Errorf("module %q: %w", src.ModuleName, err)
	}
	if src.EngineVersionOverride == "" && versions.DeclaredEngine != "" && versions.DeclaredEngine != src.ConfigEngineVersion {
		warnDangEngineVersionMismatch(ctx, src, configPath, src.ConfigEngineVersion, versions.DeclaredEngine)
	}
	src.EngineVersion = versions.Engine
	src.DangVersion = versions.DangString()
	src.DangVersionDeclared = versions.DangDeclared
	return nil
}

// warnDangEngineVersionMismatch tells the user that the Dagger version a Dang
// module's dang.toml declares wins over the engineVersion of its manifest,
// which disagrees: in the engine log, and on a span of its own, which the
// user's progress output shows.
func warnDangEngineVersionMismatch(ctx context.Context, src *core.ModuleSource, configPath, manifestVersion, declared string) {
	msg := fmt.Sprintf("module %q: %s declares dagger %s, but %s declares engineVersion %s; using %s from %s",
		src.ModuleName, configPath, declared, moduleSourceConfigFilename(src), manifestVersion, declared, configPath)
	slog.Warn(msg)
	ctx, span := core.Tracer(ctx).Start(ctx, fmt.Sprintf("warning: %s overrides engineVersion", configPath))
	defer span.End()
	stdio := telemetry.SpanStdio(ctx, core.InstrumentationLibrary)
	defer stdio.Close()
	fmt.Fprintf(stdio.Stderr, "WARNING: %s\n", msg)
}

// loadConfiguredModuleSource performs the source-independent half of module
// loading after the source kind, root, and config filename have been resolved.
// All filesystem access goes through ModuleSourceFS, so callers do not need to
// know whether the source is backed by the host, Git, a Directory, or a
// Workspace.
func (s *moduleSourceSchema) loadConfiguredModuleSource(ctx context.Context, src *core.ModuleSource) error {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return err
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return err
	}
	bk, err := query.Engine(ctx)
	if err != nil {
		return fmt.Errorf("module source engine client: %w", err)
	}

	configContents, err := core.NewModuleSourceFS(bk, src).ReadFile(ctx, moduleSourceConfigFilename(src))
	if err != nil {
		return fmt.Errorf("read module config: %w", err)
	}
	err = s.initFromModConfig(configContents, src)
	if err != nil {
		return err
	}
	if src.NativeManifest {
		srcFS := core.NewModuleSourceFS(bk, src)
		// Asked first: progress output shows a failed read's stat error, not this one.
		_, found, err := srcFS.Exists(ctx, dangv2.ConfigFilename)
		if err != nil {
			return fmt.Errorf("module %q: find %s: %w", src.ModuleName, dangv2.ConfigFilename, err)
		}
		if !found {
			return fmt.Errorf("module %q: a native module requires %s", src.ModuleName, dangv2.ConfigFilename)
		}
		dangConfig, err := srcFS.ReadFile(ctx, dangv2.ConfigFilename)
		if err != nil {
			return fmt.Errorf("module %q: read %s: %w", src.ModuleName, dangv2.ConfigFilename, err)
		}
		// The dang.toml version stands in for the engineVersion a native
		// manifest lacks, so a source that stops reading dang.toml, as after
		// an SDK change, keeps it rather than the oldest version.
		src.ConfigDependencies, src.ConfigEngineVersion, err = dangv2.NativeModuleDependencies(dangv2.ConfigFilename, dangConfig)
		if err != nil {
			return fmt.Errorf("module %q: %w", src.ModuleName, err)
		}
	}

	var eg errgroup.Group
	eg.Go(func() error {
		if err := s.loadModuleSourceContext(ctx, src); err != nil {
			return fmt.Errorf("load module source context: %w", err)
		}
		if err := checkModuleSourceGitignore(ctx, src); err != nil {
			return err
		}
		if src.SDK != nil {
			loaded, err := loadModuleSourceSDK(ctx, query, src.SDK, src)
			if err != nil {
				return fmt.Errorf("load module source SDK: %w", err)
			}
			src.SDKImpl = loaded
		}
		return nil
	})

	resolveDeps := func(eg *errgroup.Group, deps []*modules.ModuleConfigDependency) []dagql.ObjectResult[*core.ModuleSource] {
		resolved := make([]dagql.ObjectResult[*core.ModuleSource], len(deps))
		for i, depCfg := range deps {
			eg.Go(func() error {
				dep, err := core.ResolveDepToSource(ctx, bk, dag, src, depCfg.Source, depCfg.Pin, depCfg.Name)
				if err != nil {
					return fmt.Errorf("resolve module dependency: %w", err)
				}
				resolved[i] = dep
				return nil
			})
		}
		return resolved
	}
	src.Dependencies = resolveDeps(&eg, src.ConfigDependencies)
	if err := eg.Wait(); err != nil {
		return err
	}
	// Finding the entrypoint's dang.toml, as resolveDangVersions does, needs
	// the module context, so its dependencies resolve after it loads.
	entrypointDeps, err := entrypointDangDependencies(ctx, dag, src)
	if err != nil {
		return err
	}
	var entrypointEg errgroup.Group
	resolved := resolveDeps(&entrypointEg, entrypointDeps)
	if err := entrypointEg.Wait(); err != nil {
		return err
	}
	src.ConfigDependencies = append(src.ConfigDependencies, entrypointDeps...)
	src.Dependencies = append(src.Dependencies, resolved...)
	if err := s.resolveModuleSourceVersions(ctx, src); err != nil {
		return err
	}
	if err := s.loadEntrypointSources(ctx, src); err != nil {
		return err
	}
	if err := src.LoadUserDefaults(ctx); err != nil {
		return fmt.Errorf("load module source user defaults: %w", err)
	}
	return nil
}

// entrypointDangDependencies reads the dependencies that the dang.toml
// governing a Dang entrypoint declares (see dangv2.ModuleDependencies). They
// feed the entrypoint only, as its manifest's do, and a name both declare is
// refused.
func entrypointDangDependencies(ctx context.Context, dag *dagql.Server, src *core.ModuleSource) ([]*modules.ModuleConfigDependency, error) {
	if src.Entrypoint == nil {
		return nil, nil
	}
	configPath, contents, found, err := entrypoint.FindConfigFile(ctx, dag, src, dangv2.ConfigFilename)
	if err != nil {
		return nil, fmt.Errorf("module %q entrypoint: find %s: %w", src.ModuleName, dangv2.ConfigFilename, err)
	}
	if !found {
		return nil, nil
	}
	local, err := entrypoint.IsLocalSource(ctx, src)
	if err != nil {
		return nil, err
	}
	var dir string
	if local {
		dir, err = filepath.Rel(cmp.Or(src.SourceRootSubpath, "."), filepath.Dir(configPath))
		if err != nil {
			return nil, err
		}
	}
	deps, err := dangv2.ModuleDependencies(configPath, filepath.ToSlash(dir), contents)
	if err != nil {
		return nil, fmt.Errorf("module %q entrypoint: %w", src.ModuleName, err)
	}
	for _, dep := range deps {
		if slices.ContainsFunc(src.ConfigDependencies, func(d *modules.ModuleConfigDependency) bool { return d.Name == dep.Name }) {
			return nil, fmt.Errorf("module %q: dependency %q is declared in both %s and %s", src.ModuleName, dep.Name, moduleSourceConfigFilename(src), configPath)
		}
	}
	return deps, nil
}

// entrypointDangDependenciesFrom is entrypointDangDependencies for the readers
// that load no module context, through exists and read, which take paths
// relative to the module directory. It finds the file as
// entrypoint.FindConfigFile does, for an entrypoint whose source is a path
// these readers can tell without the context, and none otherwise.
func entrypointDangDependenciesFrom(
	ep *modules.ModuleEntrypointConfig,
	exists func(string) (bool, error),
	read func(string) ([]byte, error),
) ([]*modules.ModuleConfigDependency, error) {
	if ep == nil || strings.Contains(ep.Source, ":") || !workspace.IsLocalRef(ep.Source, "") {
		return nil, nil
	}
	dir := filepath.Clean(ep.Source)
	if !filepath.IsLocal(dir) {
		return nil, nil
	}
	for {
		configPath := filepath.Join(dir, dangv2.ConfigFilename)
		found, err := exists(configPath)
		if err != nil {
			return nil, err
		}
		if found {
			data, err := read(configPath)
			if err != nil {
				return nil, err
			}
			return dangv2.ModuleDependencies(configPath, dir, data)
		}
		if dir == "." {
			return nil, nil
		}
		dir = filepath.Dir(dir)
	}
}

// reloadModuleSourceContext starts from raw files again, resolves the current
// config and API-chain overrides, then evaluates sources using those versions.
func (s *moduleSourceSchema) reloadModuleSourceContext(ctx context.Context, src *core.ModuleSource) error {
	if err := s.loadModuleSourceContext(ctx, src); err != nil {
		return err
	}
	if err := s.resolveModuleSourceVersions(ctx, src); err != nil {
		return err
	}
	return s.loadEntrypointSources(ctx, src)
}

// loadEntrypointSources adds what the entrypoint's sources member returns to
// the module context. It runs while the source loads, because dependents and
// the declaredClients input hash the module digest without loading the module.
func (s *moduleSourceSchema) loadEntrypointSources(ctx context.Context, src *core.ModuleSource) (rerr error) {
	if src.Entrypoint == nil {
		return nil
	}
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return err
	}
	entryDir, local, err := entrypoint.LocalDirectory(ctx, dag, src)
	if err != nil || !local {
		return err
	}
	declared := false
	err = entryDir.Self().Mount(ctx, entryDir, func(dir string) error {
		declared, err = dangv2.DeclaresEntrypointSources(ctx, dir, src.DangVersion)
		return err
	})
	if err != nil {
		return fmt.Errorf("scan module entrypoint source: %w", err)
	}
	if !declared {
		return nil
	}
	ctx, span := core.Tracer(ctx).Start(ctx, fmt.Sprintf("entrypoint sources: %s", src.ModuleName), telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)
	fail := func(err error) error {
		return fmt.Errorf("module %q entrypoint %s: %w", src.ModuleName, dangv2.EntrypointSourcesMember, err)
	}

	workspace, err := entrypoint.SourcesWorkspace(ctx, dag, src)
	if err != nil {
		return fail(err)
	}
	deps, err := s.defaultSchemaBuilderForEngineVersion(ctx, src.EngineVersion)
	if err != nil {
		return fail(err)
	}
	// Evaluating sources type-checks the whole entrypoint, so the schema holds
	// the dependencies the rest of it calls, such as dagger/go for a Go
	// module's dispatch.
	for _, depSrc := range src.Dependencies {
		var depMod dagql.ObjectResult[*core.Module]
		if err := dag.Select(ctx, depSrc, &depMod, dagql.Selector{Field: "asModule"}); err != nil {
			return fail(fmt.Errorf("load entrypoint dependency: %w", err))
		}
		deps = deps.Append(core.NewUserMod(depMod))
	}
	schemaFile, err := deps.SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return fail(fmt.Errorf("get entrypoint schema: %w", err))
	}
	sources, err := dangv2.EntrypointSources(ctx, src, entryDir, schemaFile, workspace)
	if err != nil {
		return fail(err)
	}
	configPath := filepath.Join(src.SourceRootSubpath, moduleSourceConfigFilename(src))
	if _, exists, err := core.StatFSExists(ctx, &core.DirectoryStatFS{Dir: sources}, configPath); err != nil || !exists {
		return errors.Join(fail(fmt.Errorf("the returned directory has no %s; return the files at their paths from the workspace root", configPath)), err)
	}
	moduleContext := src.ContextDirectory
	if src.Kind == core.ModuleSourceKindDir && src.Workspace.Self() == nil {
		// A directory source's context is the whole directory. Keep the
		// module's own files of it, as a Git module context does, so that
		// sources decides what else the module builds from.
		err := dag.Select(ctx, src.DirSrc.OriginalContextDir, &moduleContext, dagql.Selector{
			Field: "filter",
			Args: []dagql.NamedInput{
				{Name: "include", Value: dagql.ArrayInput[dagql.String](dagql.NewStringArray(moduleSourceContextIncludes(src)...))},
			},
		})
		if err != nil {
			return fail(err)
		}
	}
	contextDir, err := mergeEntrypointSources(ctx, dag, sources, moduleContext)
	if err != nil {
		return fail(err)
	}
	src.ContextDirectory = contextDir
	slog.Info("entrypoint sources evaluated", "module", src.ModuleName)
	return nil
}

// mergeEntrypointSources overlays the module's own files as the engine loads
// them without sources, so the module directory holds what it holds without
// the member, .gitignore handling included. It drops repository metadata from
// both: .git/config can hold credentials, and .git changes on every fetch.
func mergeEntrypointSources(
	ctx context.Context,
	dag *dagql.Server,
	sources dagql.ObjectResult[*core.Directory],
	moduleContext dagql.ObjectResult[*core.Directory],
) (dagql.ObjectResult[*core.Directory], error) {
	var merged dagql.ObjectResult[*core.Directory]
	contextID, err := moduleContext.ID()
	if err != nil {
		return merged, err
	}
	err = dag.Select(ctx, sources, &merged,
		dagql.Selector{Field: "withDirectory", Args: []dagql.NamedInput{
			{Name: "path", Value: dagql.String("/")},
			{Name: "source", Value: dagql.NewID[*core.Directory](contextID)},
		}},
		dagql.Selector{Field: "filter", Args: []dagql.NamedInput{
			{Name: "exclude", Value: dagql.ArrayInput[dagql.String]{".git", "**/.git"}},
		}},
	)
	return merged, err
}

// load (or re-load) the context directory for the given module source
func (s *moduleSourceSchema) loadModuleSourceContext(
	ctx context.Context,
	src *core.ModuleSource,
) error {
	if src.Kind == core.ModuleSourceKindDir && src.Workspace.Self() == nil {
		// Do not resolve config from a previous sources result: sources may
		// return a dang.toml, but it does not govern its own evaluation.
		if src.DirSrc != nil && src.DirSrc.OriginalContextDir.Self() != nil {
			src.ContextDirectory = src.DirSrc.OriginalContextDir
		}
		return nil
	}

	// A Git tree holds only committed files, which ignore rules must not drop,
	// whether the source reads the tree directly or through its workspace.
	contextDir, err := core.NewModuleSourceFS(nil, src).ContextDirectory(ctx, core.CopyFilter{
		Include:   moduleSourceContextIncludes(src),
		Gitignore: src.Kind == core.ModuleSourceKindLocal || (src.Workspace.Self() != nil && src.Kind != core.ModuleSourceKindGit),
	})
	if err != nil {
		return err
	}
	src.ContextDirectory = contextDir
	return nil
}

func moduleSourceContextIncludes(src *core.ModuleSource) []string {
	// we load the includes specified by the user in the module config (if any) plus a few
	// prepended paths that are always loaded
	fullIncludePaths := []string{
		// always load the config file
		src.SourceRootSubpath + "/" + moduleSourceConfigFilename(src),
	}

	sourcePath := src.SourceSubpath
	if sourcePath == "" {
		// with no source dir, load the source root; this supports use cases like an sdk-less module w/ a pyproject.toml
		// that's now going to be upgraded to using the python sdk and needs pyproject.toml to be loaded
		sourcePath = src.SourceRootSubpath
	}
	if sourcePath == "." {
		// "." ends up matching nothing, so we convert it to "*"
		sourcePath = "*"
	}
	fullIncludePaths = append(fullIncludePaths, sourcePath)
	if src.Entrypoint == nil && isDangSDKModule(src) {
		// The dang.toml governing a Dang module's source may sit between its
		// source directory and its module directory (see
		// resolveDangVersions).
		fullIncludePaths = append(fullIncludePaths, dangConfigIncludes(src)...)
	}
	return append(fullIncludePaths, src.RebasedIncludePaths...)
}

// dangConfigIncludes are the dang.toml paths of the directories above a Dang
// module's source directory, up to its module directory, which the context
// holds no other way.
func dangConfigIncludes(src *core.ModuleSource) []string {
	from := filepath.Clean(cmp.Or(src.SourceSubpath, "."))
	root := filepath.Clean(cmp.Or(src.SourceRootSubpath, "."))
	if from == root || (root != "." && !strings.HasPrefix(from, root+string(filepath.Separator))) {
		return nil
	}
	var includes []string
	for dir := filepath.Dir(from); ; dir = filepath.Dir(dir) {
		includes = append(includes, filepath.Join(dir, dangv2.ConfigFilename))
		if dir == root || dir == "." {
			return includes
		}
	}
}

func (s *moduleSourceSchema) moduleSourceSubpath(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	return src.SourceSubpath, nil
}

// moduleSourceUserDefaults is the source's user defaults, as the calling
// session read them. Its result is bound to that session: it holds the
// lines, which the source holds only by their secret's handle
// (ModuleSource.UserDefaults), so it is neither saved nor sent.
func (s *moduleSourceSchema) moduleSourceUserDefaults(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (*core.EnvFile, error) {
	dagql.BindToSession(ctx)
	return src.UserDefaultsEnvFile(ctx)
}

func (s *moduleSourceSchema) moduleSourceOriginalSubpath(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	return src.OriginalSubpath, nil
}

func (s *moduleSourceSchema) moduleSourceDigest(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	digestForSDK, err := src.SourceImplementationDigest(ctx)
	if err != nil {
		return "", err
	}
	return digestForSDK.String(), nil
}

func (s *moduleSourceSchema) moduleSourceRebasedIncludePaths(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) ([]string, error) {
	return src.RebasedIncludePaths, nil
}

func (s *moduleSourceSchema) moduleSourceWithSourceSubpath(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Path string
	},
) (*core.ModuleSource, error) {
	src = src.EditedClone()
	src.SourceSubpath = filepath.Join(src.SourceRootSubpath, args.Path)

	contextRootPath := "/"
	if src.Kind == core.ModuleSourceKindLocal {
		contextRootPath = src.Local.ContextDirectoryPath
	}

	relPath, err := pathutil.LexicalRelativePath(
		filepath.Join(contextRootPath, src.SourceRootSubpath),
		filepath.Join(contextRootPath, src.SourceSubpath),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get relative path from source root to source subpath: %w", err)
	}
	if !filepath.IsLocal(relPath) {
		return nil, fmt.Errorf("local module source subpath %q escapes source root %q", relPath, src.SourceRootSubpath)
	}

	// reload context since the subpath impacts what we implicitly include in the load
	err = s.reloadModuleSourceContext(ctx, src)
	switch {
	case err == nil:
	case codes.NotFound == status.Code(err) && src.Kind == core.ModuleSourceKindLocal:
		// corner case: dagger init can be called on a context dir that doesn't exist yet
		// (e.g. called outside a .git context and the source root dir doesn't exist because
		// it's expected to be created when exporting the generated context dir)
		// we tolerate a not found error in this case, but discard any old
		// context and resolve defaults rather than keeping its Dang settings.
		src.ContextDirectory = dagql.ObjectResult[*core.Directory]{}
		if err := s.resolveModuleSourceVersions(ctx, src); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("failed to reload module source context: %w", err)
	}

	if err := src.LoadUserDefaults(ctx); err != nil {
		return nil, fmt.Errorf("load user defaults: %w", err)
	}
	return src, nil
}

func (s *moduleSourceSchema) moduleSourceAsString(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	return src.AsString(), nil
}

func (s *moduleSourceSchema) moduleSourcePin(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	return src.Pin(), nil
}

func (s *moduleSourceSchema) moduleSourceWithName(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Name string
	},
) (*core.ModuleSource, error) {
	src = src.Clone()
	src.ModuleName = args.Name
	if src.ModuleOriginalName == "" {
		src.ModuleOriginalName = args.Name
	}

	// Reload user defaults with new name
	if err := src.LoadUserDefaults(ctx); err != nil {
		return nil, fmt.Errorf("load user defaults: %w", err)
	}
	return src, nil
}

func (s *moduleSourceSchema) moduleSourceWithIncludes(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Patterns []string
	},
) (*core.ModuleSource, error) {
	if len(args.Patterns) == 0 {
		return src, nil
	}

	src = src.EditedClone()
	src.IncludePaths = append(src.IncludePaths, args.Patterns...)
	rebasedIncludes, err := rebasePatterns(args.Patterns, src.SourceRootSubpath)
	if err != nil {
		return nil, fmt.Errorf("failed to rebase include paths: %w", err)
	}
	src.RebasedIncludePaths = append(src.RebasedIncludePaths, rebasedIncludes...)

	// reload context in case includes have changed it
	err = s.reloadModuleSourceContext(ctx, src)
	switch {
	case err == nil:
	case codes.NotFound == status.Code(err) && src.Kind == core.ModuleSourceKindLocal:
		// corner case: dagger init can be called on a context dir that doesn't exist yet
		// (e.g. called outside a .git context and the source root dir doesn't exist because
		// it's expected to be created when exporting the generated context dir)
		// we tolerate a not found error in this case, but discard any old
		// context and resolve defaults rather than keeping its Dang settings.
		src.ContextDirectory = dagql.ObjectResult[*core.Directory]{}
		if err := s.resolveModuleSourceVersions(ctx, src); err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("failed to reload module source context: %w", err)
	}

	return src, nil
}

func (s *moduleSourceSchema) moduleSourceWithSDK(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Source string
	},
) (*core.ModuleSource, error) {
	wasDang := src.Entrypoint != nil || isDangSDKModule(src)
	src = src.EditedClone()
	if args.Source == "" {
		src.SDK = nil
		src.SDKImpl = nil
	} else {
		if src.SDK == nil {
			src.SDK = &core.SDKConfig{}
		}
		src.SDK.Source = args.Source
	}
	src.NativeManifest = src.NativeManifest && isDangSDKModule(src)

	// Source paths and the SDK decide which dang.toml files the raw context
	// includes. Rebuild that context even when switching away from Dang, so
	// neither the old versions nor generated sources survive the switch.
	needsContext := wasDang || src.Entrypoint != nil || isDangSDKModule(src)
	if args.Source != "" && src.SourceSubpath == "" {
		src.SourceSubpath = src.SourceRootSubpath
		needsContext = true
	}
	if needsContext {
		err := s.reloadModuleSourceContext(ctx, src)
		switch {
		case err == nil:
		case codes.NotFound == status.Code(err) && src.Kind == core.ModuleSourceKindLocal:
			// dagger init may not have a context directory yet.
			src.ContextDirectory = dagql.ObjectResult[*core.Directory]{}
			if err := s.resolveModuleSourceVersions(ctx, src); err != nil {
				return nil, err
			}
		default:
			return nil, fmt.Errorf("failed to reload context after setting SDK: %w", err)
		}
	}

	if args.Source != "" {
		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return nil, err
		}
		src.SDKImpl, err = loadModuleSourceSDK(ctx, query, src.SDK, src)
		if err != nil {
			return nil, fmt.Errorf("failed to load sdk for module source: %w", err)
		}
	}

	// New SDK means new exposed functions and types. Different .env entries might match.
	if err := src.LoadUserDefaults(ctx); err != nil {
		return nil, fmt.Errorf("load user defaults: %w", err)
	}
	return src, nil
}

func (s *moduleSourceSchema) moduleSourceDirectory(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args struct {
		Path string
	},
) (inst dagql.Result[*core.Directory], err error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	parentDirPath := src.Self().SourceSubpath
	if parentDirPath == "" {
		parentDirPath = src.Self().SourceRootSubpath
	}
	path := filepath.Join(parentDirPath, args.Path)

	err = dag.Select(ctx, src.Self().ContextDirectory, &inst,
		dagql.Selector{
			Field: "directory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(path)},
			},
		},
	)
	return inst, err
}

func (s *moduleSourceSchema) moduleSourceCloneRef(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindGit {
		return "", fmt.Errorf("module source is not a git module: %s", src.Kind)
	}

	return src.Git.CloneRef, nil
}

func (s *moduleSourceSchema) moduleSourceCloneURL(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindGit {
		return "", fmt.Errorf("module source is not a git module: %s", src.Kind)
	}

	return src.Git.CloneRef, nil
}

func (s *moduleSourceSchema) moduleSourceHTMLURL(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindGit {
		return "", fmt.Errorf("module source is not a git module: %s", src.Kind)
	}

	return src.Git.HTMLURL, nil
}

func (s *moduleSourceSchema) moduleSourceHTMLRepoURL(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindGit {
		return "", nil
	}

	return src.Git.HTMLRepoURL, nil
}

func (s *moduleSourceSchema) moduleSourceVersion(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindGit {
		return "", nil
	}

	return src.Git.Version, nil
}

func (s *moduleSourceSchema) moduleSourceCommit(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindGit {
		return "", nil
	}

	return src.Git.Commit, nil
}

func (s *moduleSourceSchema) moduleSourceRepoRootPath(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindGit {
		return "", fmt.Errorf("module source is not a git module: %s", src.Kind)
	}

	return src.Git.RepoRootPath, nil
}

func (s *moduleSourceSchema) moduleSourceWithEngineVersion(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Version string
	},
) (*core.ModuleSource, error) {
	src = src.EditedClone()

	engineVersion := args.Version
	switch engineVersion {
	case "":
		engineVersion = engine.MinimumModuleVersion
	case modules.EngineVersionLatest:
		engineVersion = engine.Version
	}
	src.EngineVersionOverride = engine.NormalizeVersion(engineVersion)
	if src.Entrypoint != nil {
		// sources uses both the API view and grammar. Re-evaluate it from raw
		// context, not its previous output, at the explicitly selected view.
		if err := s.reloadModuleSourceContext(ctx, src); err != nil {
			return nil, err
		}
	} else if err := s.resolveModuleSourceVersions(ctx, src); err != nil {
		return nil, err
	}

	return src, nil
}

func (s *moduleSourceSchema) moduleSourceLocalContextDirectoryPath(
	ctx context.Context,
	src *core.ModuleSource,
	args struct{},
) (string, error) {
	if src.Kind != core.ModuleSourceKindLocal {
		return "", fmt.Errorf("module source is not local")
	}
	return src.Local.ContextDirectoryPath, nil
}

func (s *moduleSourceSchema) generatedCodeWithVCSGeneratedPaths(ctx context.Context, code *core.GeneratedCode, args struct {
	Paths []string
},
) (*core.GeneratedCode, error) {
	return code.WithVCSGeneratedPaths(args.Paths), nil
}

func (s *moduleSourceSchema) generatedCodeWithVCSIgnoredPaths(ctx context.Context, code *core.GeneratedCode, args struct {
	Paths []string
},
) (*core.GeneratedCode, error) {
	return code.WithVCSIgnoredPaths(args.Paths), nil
}

// moduleRelationTypeAccessor provides unified access to dependencies or
// toolchains in a ModuleSource.
type moduleRelationTypeAccessor struct {
	typ core.ModuleRelationType
}

func (a moduleRelationTypeAccessor) getItems(src *core.ModuleSource) []dagql.ObjectResult[*core.ModuleSource] {
	return src.GetRelatedModules(a.typ)
}

func (a moduleRelationTypeAccessor) setItems(src *core.ModuleSource, items []dagql.ObjectResult[*core.ModuleSource]) {
	src.SetRelatedModules(a.typ, items)
}

// validateAndCollectRelatedModules validates new related modules and returns
// all related modules (new + existing).
func (s *moduleSourceSchema) validateAndCollectRelatedModules(
	parentSrc *core.ModuleSource,
	newRelatedModules []dagql.ObjectResult[*core.ModuleSource],
	accessor moduleRelationTypeAccessor,
) ([]dagql.ObjectResult[*core.ModuleSource], error) {
	var allRelatedModules []dagql.ObjectResult[*core.ModuleSource]

	for _, newRelatedModule := range newRelatedModules {
		switch parentSrc.Kind {
		case core.ModuleSourceKindLocal:
			switch newRelatedModule.Self().Kind {
			case core.ModuleSourceKindLocal:
				contextRelPath, err := pathutil.LexicalRelativePath(
					parentSrc.Local.ContextDirectoryPath,
					newRelatedModule.Self().Local.ContextDirectoryPath,
				)
				if err != nil {
					return nil, fmt.Errorf("failed to get relative path from parent context to %s context: %w", accessor.typ, err)
				}
				if !filepath.IsLocal(contextRelPath) {
					return nil, fmt.Errorf("local module %s context directory %q is not in parent context directory %q",
						accessor.typ, newRelatedModule.Self().Local.ContextDirectoryPath, parentSrc.Local.ContextDirectoryPath)
				}
				allRelatedModules = append(allRelatedModules, newRelatedModule)

			case core.ModuleSourceKindGit:
				allRelatedModules = append(allRelatedModules, newRelatedModule)

			default:
				return nil, fmt.Errorf("unhandled module source kind: %s", newRelatedModule.Self().Kind)
			}

		case core.ModuleSourceKindGit:
			switch newRelatedModule.Self().Kind {
			case core.ModuleSourceKindLocal:
				return nil, fmt.Errorf("cannot add local module source as %s of git module source", accessor.typ)

			case core.ModuleSourceKindGit:
				allRelatedModules = append(allRelatedModules, newRelatedModule)

			default:
				return nil, fmt.Errorf("unhandled module source kind: %s", newRelatedModule.Self().Kind)
			}

		case core.ModuleSourceKindDir:
			switch newRelatedModule.Self().Kind {
			case core.ModuleSourceKindDir, core.ModuleSourceKindGit:
				allRelatedModules = append(allRelatedModules, newRelatedModule)
			default:
				return nil, fmt.Errorf("unhandled module source kind: %s", newRelatedModule.Self().Kind)
			}

		default:
			return nil, fmt.Errorf("unhandled module source kind: %s", parentSrc.Kind)
		}
	}

	allRelatedModules = append(allRelatedModules, accessor.getItems(parentSrc)...)
	return allRelatedModules, nil
}

// deduplicateAndSortItems deduplicates items by symbolic name, validates name
// uniqueness, and sorts by name.
func (s *moduleSourceSchema) deduplicateAndSortItems(
	items []dagql.ObjectResult[*core.ModuleSource],
	accessor moduleRelationTypeAccessor,
) ([]dagql.ObjectResult[*core.ModuleSource], error) {
	symbolicItems := make(map[string]dagql.ObjectResult[*core.ModuleSource], len(items))
	itemNames := make(map[string]dagql.ObjectResult[*core.ModuleSource], len(items))

	for _, item := range items {
		var symbolicItemStr string
		switch item.Self().Kind {
		case core.ModuleSourceKindLocal:
			symbolicItemStr = filepath.Join(item.Self().Local.ContextDirectoryPath, item.Self().SourceRootSubpath)
		case core.ModuleSourceKindGit:
			symbolicItemStr = item.Self().Git.CloneRef
			if item.Self().SourceRootSubpath != "" {
				symbolicItemStr += "/" + strings.TrimPrefix(item.Self().SourceRootSubpath, "/")
			}
			if accessor.typ == core.ModuleRelationTypeToolchain {
				if item.Self().Git.Version != "" {
					symbolicItemStr += "@" + item.Self().Git.Version
				} else if item.Self().Git.Commit != "" {
					symbolicItemStr += "@" + item.Self().Git.Commit
				}
			}
		case core.ModuleSourceKindDir:
			if item.Self().DirSrc == nil || item.Self().DirSrc.OriginalContextDir.Self() == nil {
				return nil, fmt.Errorf("directory module source %q has no original context", item.Self().ModuleName)
			}
			contextID, err := item.Self().DirSrc.OriginalContextDir.ID()
			if err != nil {
				return nil, fmt.Errorf("directory module source %q context ID: %w", item.Self().ModuleName, err)
			}
			encodedContextID, err := contextID.Encode()
			if err != nil {
				return nil, fmt.Errorf("encode directory module source %q context ID: %w", item.Self().ModuleName, err)
			}
			symbolicItemStr = encodedContextID + "\x00" + filepath.Clean(item.Self().SourceRootSubpath)
		}

		if _, isDuplicateSymbolic := symbolicItems[symbolicItemStr]; isDuplicateSymbolic {
			continue
		}
		symbolicItems[symbolicItemStr] = item

		if _, isDuplicateName := itemNames[item.Self().ModuleName]; isDuplicateName {
			return nil, fmt.Errorf("duplicate %s name %q", accessor.typ, item.Self().ModuleName)
		}
		itemNames[item.Self().ModuleName] = item
	}

	finalItems := make([]dagql.ObjectResult[*core.ModuleSource], 0, len(symbolicItems))
	for _, item := range symbolicItems {
		finalItems = append(finalItems, item)
	}
	sort.Slice(finalItems, func(i, j int) bool {
		return finalItems[i].Self().ModuleName < finalItems[j].Self().ModuleName
	})

	return finalItems, nil
}

// moduleSourceUpdateItems processes update requests for items (dependencies or
// toolchains).
func (s *moduleSourceSchema) moduleSourceUpdateItems(
	ctx context.Context,
	parentSrc dagql.ObjectResult[*core.ModuleSource],
	updateArgs []string,
	accessor moduleRelationTypeAccessor,
) ([]core.ModuleSourceID, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}
	// Updating a module dependency is an explicit request to resolve it live.
	// Do not let the consuming workspace's lock reuse the old resolution or
	// record this module-authoring operation back into that workspace's lock.
	updateCtx := withoutWorkspaceLookupLock(ctx)

	type updateReq struct {
		symbolic string
		version  string
	}
	updateReqs := make(map[updateReq]struct{}, len(updateArgs))
	for _, updateArg := range updateArgs {
		req := updateReq{}
		req.symbolic, req.version, _ = strings.Cut(updateArg, "@")
		updateReqs[req] = struct{}{}
	}

	var newUpdatedArgs []core.ModuleSourceID
	for _, existingItem := range accessor.getItems(parentSrc.Self()) {
		if len(updateReqs) == 0 {
			if existingItem.Self().Kind == core.ModuleSourceKindLocal {
				continue
			}

			var updatedItem dagql.ObjectResult[*core.ModuleSource]
			err := dag.Select(updateCtx, dag.Root(), &updatedItem,
				dagql.Selector{
					Field: "moduleSource",
					Args: []dagql.NamedInput{
						{Name: "refString", Value: dagql.String(moduleSourceDeclaredRef(existingItem.Self()))},
					},
				},
			)
			if err != nil {
				return nil, fmt.Errorf("failed to load existing %s: %w", accessor.typ, err)
			}

			updatedItemID, err := updatedItem.ID()
			if err != nil {
				return nil, fmt.Errorf("failed to get updated %s ID: %w", accessor.typ, err)
			}
			newUpdatedArgs = append(newUpdatedArgs, dagql.NewID[*core.ModuleSource](updatedItemID))
			continue
		}

		if existingItem.Self().Kind == core.ModuleSourceKindLocal {
			for updateReq := range updateReqs {
				if updateReq.symbolic == existingItem.Self().ModuleName {
					return nil, fmt.Errorf("updating local %s is not supported", accessor.typ.Plural())
				}

				var contextRoot string
				switch parentSrc.Self().Kind {
				case core.ModuleSourceKindLocal:
					contextRoot = parentSrc.Self().Local.ContextDirectoryPath
				case core.ModuleSourceKindGit:
					contextRoot = "/"
				default:
					return nil, fmt.Errorf("unknown module source kind: %s", parentSrc.Self().Kind)
				}

				parentSrcRoot := filepath.Join(contextRoot, parentSrc.Self().SourceRootSubpath)
				itemSrcRoot := filepath.Join(contextRoot, existingItem.Self().SourceRootSubpath)
				existingSymbolic, err := pathutil.LexicalRelativePath(parentSrcRoot, itemSrcRoot)
				if err != nil {
					return nil, fmt.Errorf("failed to get relative path: %w", err)
				}

				if updateReq.symbolic == existingSymbolic {
					return nil, fmt.Errorf("updating local %s is not supported", accessor.typ.Plural())
				}
			}
			continue
		}

		existingName := existingItem.Self().ModuleName
		existingSymbolic := existingItem.Self().Git.CloneRef
		if itemSrcRoot := existingItem.Self().SourceRootSubpath; itemSrcRoot != "" {
			existingSymbolic += "/" + strings.TrimPrefix(itemSrcRoot, "/")
		}
		existingSymbolicWithVersion := existingSymbolic
		if existingItem.Self().Git.Version != "" {
			existingSymbolicWithVersion += "@" + existingItem.Self().Git.Version
		} else if existingItem.Self().Git.Commit != "" {
			existingSymbolicWithVersion += "@" + existingItem.Self().Git.Commit
		}

		matched := false
		for updateReq := range updateReqs {
			if updateReq.symbolic != existingName && updateReq.symbolic != existingSymbolic && updateReq.symbolic != existingSymbolicWithVersion {
				continue
			}
			matched = true
			delete(updateReqs, updateReq)

			updateRef := moduleSourceDeclaredRef(existingItem.Self())
			if updateReq.version != "" {
				updateRef = replaceModuleRefVersion(updateRef, updateReq.version)
			}

			var updatedItem dagql.ObjectResult[*core.ModuleSource]
			err := dag.Select(updateCtx, dag.Root(), &updatedItem,
				dagql.Selector{
					Field: "moduleSource",
					Args: []dagql.NamedInput{
						{Name: "refString", Value: dagql.String(updateRef)},
					},
				},
			)
			if err != nil {
				return nil, fmt.Errorf("failed to load updated %s: %w", accessor.typ, err)
			}

			updatedItemID, err := updatedItem.ID()
			if err != nil {
				return nil, fmt.Errorf("failed to get updated %s ID: %w", accessor.typ, err)
			}
			newUpdatedArgs = append(newUpdatedArgs, dagql.NewID[*core.ModuleSource](updatedItemID))
			break
		}

		if !matched {
			existingItemID, err := existingItem.ID()
			if err != nil {
				return nil, fmt.Errorf("failed to get existing %s ID: %w", accessor.typ, err)
			}
			newUpdatedArgs = append(newUpdatedArgs, dagql.NewID[*core.ModuleSource](existingItemID))
		}
	}

	if len(updateReqs) > 0 {
		items := make([]string, 0, len(updateReqs))
		for updateReq := range updateReqs {
			items = append(items, updateReq.symbolic)
		}
		return nil, fmt.Errorf("%s %q was requested to be updated, but it is not found in the %s list", accessor.typ, strings.Join(items, ","), accessor.typ.Plural())
	}

	return newUpdatedArgs, nil
}

// moduleSourceRemoveItems processes removal requests for items (dependencies or
// toolchains).
func (s *moduleSourceSchema) moduleSourceRemoveItems(
	ctx context.Context,
	parentSrc *core.ModuleSource,
	removeArgs []string,
	accessor moduleRelationTypeAccessor,
) (*core.ModuleSource, error) {
	parentSrc = parentSrc.EditedClone()

	var filteredItems []dagql.ObjectResult[*core.ModuleSource]
	var filteredConfigItems []*modules.ModuleConfigDependency

	for i, existingItem := range accessor.getItems(parentSrc) {
		existingName := existingItem.Self().ModuleName
		var existingSymbolic, existingVersion string

		switch existingItem.Self().Kind {
		case core.ModuleSourceKindLocal:
			if parentSrc.Kind != core.ModuleSourceKindLocal {
				return nil, fmt.Errorf("cannot remove local %s from non-local module source kind %s", accessor.typ, parentSrc.Kind)
			}
			parentSrcRoot := filepath.Join(parentSrc.Local.ContextDirectoryPath, parentSrc.SourceRootSubpath)
			itemSrcRoot := filepath.Join(parentSrc.Local.ContextDirectoryPath, existingItem.Self().SourceRootSubpath)
			var err error
			existingSymbolic, err = pathutil.LexicalRelativePath(parentSrcRoot, itemSrcRoot)
			if err != nil {
				return nil, fmt.Errorf("failed to get relative path: %w", err)
			}

		case core.ModuleSourceKindGit:
			existingSymbolic = existingItem.Self().Git.CloneRef
			if existingItem.Self().SourceRootSubpath != "" {
				existingSymbolic += "/" + strings.TrimPrefix(existingItem.Self().SourceRootSubpath, "/")
			}
			existingVersion = existingItem.Self().Git.Version

		case core.ModuleSourceKindDir:
			if parentSrc.Kind != core.ModuleSourceKindDir {
				return nil, fmt.Errorf("cannot remove directory %s from module source kind %s", accessor.typ, parentSrc.Kind)
			}
			parentSrcRoot := filepath.Join("/", parentSrc.SourceRootSubpath)
			itemSrcRoot := filepath.Join("/", existingItem.Self().SourceRootSubpath)
			var err error
			existingSymbolic, err = pathutil.LexicalRelativePath(parentSrcRoot, itemSrcRoot)
			if err != nil {
				return nil, fmt.Errorf("failed to get relative path: %w", err)
			}

		default:
			return nil, fmt.Errorf("unhandled %s kind: %s", accessor.typ, existingItem.Self().Kind)
		}

		keep := true
		for _, removeArg := range removeArgs {
			argSymbolic, argVersion, _ := strings.Cut(removeArg, "@")
			argSymbolic = filepath.Clean(argSymbolic)

			if argSymbolic != existingName && argSymbolic != existingSymbolic {
				continue
			}
			keep = false

			if argVersion == "" {
				break
			}

			if existingVersion == "" {
				return nil, fmt.Errorf(
					"version %q was requested to be uninstalled but the %s %q was installed without a specific version. Try re-running without specifying the version number",
					argVersion,
					accessor.typ,
					existingSymbolic,
				)
			}

			parsedGitRef, err := core.ParseGitRefString(ctx, removeArg)
			if err != nil {
				return nil, fmt.Errorf("failed to parse git ref string %q: %w", removeArg, err)
			}

			_, err = matchVersion([]string{existingVersion}, argVersion, parsedGitRef.RepoRootSubdir)
			if err != nil {
				reqModVersion := parsedGitRef.ModVersion
				if !strings.HasPrefix(reqModVersion, parsedGitRef.RepoRootSubdir) {
					reqModVersion, _ = strings.CutPrefix(reqModVersion, parsedGitRef.RepoRootSubdir+"/")
					existingVersion, _ = strings.CutPrefix(existingVersion, existingItem.Self().SourceRootSubpath+"/")
				}
				return nil, fmt.Errorf(
					"version %q was requested to be uninstalled but the %s %q was installed with %q. Try re-running without specifying the version number",
					reqModVersion,
					accessor.typ,
					existingSymbolic,
					existingVersion,
				)
			}

			break
		}

		if keep {
			filteredItems = append(filteredItems, existingItem)
			if accessor.typ == core.ModuleRelationTypeToolchain && i < len(parentSrc.ConfigToolchains) {
				filteredConfigItems = append(filteredConfigItems, parentSrc.ConfigToolchains[i])
			}
		}
	}

	accessor.setItems(parentSrc, filteredItems)
	if accessor.typ == core.ModuleRelationTypeToolchain {
		parentSrc.ConfigToolchains = filteredConfigItems
	}
	return parentSrc, nil
}

func (s *moduleSourceSchema) moduleSourceWithDependencies(
	ctx context.Context,
	parentSrc *core.ModuleSource,
	args struct {
		Dependencies []core.ModuleSourceID
	},
) (*core.ModuleSource, error) {
	parentSrc = parentSrc.EditedClone()

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	newDeps, err := collectIDObjectResults(ctx, dag, args.Dependencies)
	if err != nil {
		return nil, fmt.Errorf("failed to load module source dependencies from ids: %w", err)
	}

	accessor := moduleRelationTypeAccessor{typ: core.ModuleRelationTypeDependency}

	allDeps, err := s.validateAndCollectRelatedModules(parentSrc, newDeps, accessor)
	if err != nil {
		return nil, err
	}

	finalDeps, err := s.deduplicateAndSortItems(allDeps, accessor)
	if err != nil {
		return nil, err
	}

	accessor.setItems(parentSrc, finalDeps)
	return parentSrc, nil
}

func (s *moduleSourceSchema) moduleConfigDependencyForRelatedSource(
	parentSrc *core.ModuleSource,
	relatedSrc *core.ModuleSource,
) (*modules.ModuleConfigDependency, error) {
	depCfg := &modules.ModuleConfigDependency{
		Name: relatedSrc.ModuleName,
	}

	switch parentSrc.Kind {
	case core.ModuleSourceKindLocal:
		switch relatedSrc.Kind {
		case core.ModuleSourceKindLocal:
			parentPath, err := parentSrc.LocalContextDirectoryPath()
			if err != nil {
				return nil, err
			}
			relatedPath, err := relatedSrc.LocalContextDirectoryPath()
			if err != nil {
				return nil, err
			}
			parentSrcRoot := filepath.Join(parentPath, parentSrc.SourceRootSubpath)
			relatedSrcRoot := filepath.Join(relatedPath, relatedSrc.SourceRootSubpath)
			rel, err := pathutil.LexicalRelativePath(parentSrcRoot, relatedSrcRoot)
			if err != nil {
				return nil, fmt.Errorf("failed to get relative path: %w", err)
			}
			depCfg.Source = rel
		case core.ModuleSourceKindGit:
			setModuleConfigDependencyGitSource(depCfg, relatedSrc)
		default:
			return nil, fmt.Errorf("unhandled module source kind: %s", relatedSrc.Kind.HumanString())
		}
	case core.ModuleSourceKindGit:
		switch relatedSrc.Kind {
		case core.ModuleSourceKindLocal:
			return nil, fmt.Errorf("cannot add local module source to git module source config")
		case core.ModuleSourceKindGit:
			if parentSrc.Git.CloneRef == relatedSrc.Git.CloneRef && parentSrc.Git.Commit == relatedSrc.Git.Commit {
				parentSrcRoot := filepath.Join("/", parentSrc.SourceRootSubpath)
				relatedSrcRoot := filepath.Join("/", relatedSrc.SourceRootSubpath)
				rel, err := pathutil.LexicalRelativePath(parentSrcRoot, relatedSrcRoot)
				if err != nil {
					return nil, fmt.Errorf("failed to get relative path: %w", err)
				}
				depCfg.Source = rel
			} else {
				setModuleConfigDependencyGitSource(depCfg, relatedSrc)
			}
		default:
			return nil, fmt.Errorf("unhandled module source kind: %s", relatedSrc.Kind.HumanString())
		}
	case core.ModuleSourceKindDir:
		switch relatedSrc.Kind {
		case core.ModuleSourceKindDir:
			parentSrcRoot := filepath.Join("/", parentSrc.SourceRootSubpath)
			relatedSrcRoot := filepath.Join("/", relatedSrc.SourceRootSubpath)
			rel, err := pathutil.LexicalRelativePath(parentSrcRoot, relatedSrcRoot)
			if err != nil {
				return nil, fmt.Errorf("failed to get relative path: %w", err)
			}
			depCfg.Source = rel
		case core.ModuleSourceKindGit:
			setModuleConfigDependencyGitSource(depCfg, relatedSrc)
		default:
			return nil, fmt.Errorf(
				"parent module source kind %s cannot reference module source kind %s",
				parentSrc.Kind.HumanString(),
				relatedSrc.Kind.HumanString(),
			)
		}
	default:
		return nil, fmt.Errorf("unhandled module source kind: %s", parentSrc.Kind.HumanString())
	}

	return depCfg, nil
}

func setModuleConfigDependencyGitSource(depCfg *modules.ModuleConfigDependency, src *core.ModuleSource) {
	depCfg.Source = moduleSourceDeclaredRef(src)
	if src.Git.VersionQuery != "" {
		depCfg.Source = replaceModuleRefVersion(depCfg.Source, src.Git.VersionQuery)
	}
	depCfg.Pin = src.Git.Commit
}

func moduleSourceDeclaredRef(src *core.ModuleSource) string {
	if src.OriginalRefString != "" {
		return src.OriginalRefString
	}
	return src.AsString()
}

func replaceModuleRefVersion(refString, version string) string {
	before, _, found := strings.Cut(refString, "@")
	if found {
		return before + "@" + version
	}
	return refString + "@" + version
}

func (s *moduleSourceSchema) moduleSourceWithBlueprint(
	ctx context.Context,
	parentSrc *core.ModuleSource,
	args struct {
		Blueprint core.ModuleSourceID
	},
) (*core.ModuleSource, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	blueprints, err := collectIDObjectResults(ctx, dag, []core.ModuleSourceID{args.Blueprint})
	if err != nil {
		return nil, fmt.Errorf("failed to load blueprint module source from id: %w", err)
	}
	if len(blueprints) != 1 {
		return nil, fmt.Errorf("expected exactly one blueprint source")
	}

	depCfg, err := s.moduleConfigDependencyForRelatedSource(parentSrc, blueprints[0].Self())
	if err != nil {
		return nil, err
	}

	parentSrc = parentSrc.EditedClone()
	parentSrc.ConfigBlueprint = depCfg
	parentSrc.Blueprint = blueprints[0]
	return parentSrc, nil
}

func (s *moduleSourceSchema) moduleSourceWithToolchains(
	ctx context.Context,
	parentSrc *core.ModuleSource,
	args struct {
		Toolchains []core.ModuleSourceID
	},
) (*core.ModuleSource, error) {
	parentSrc = parentSrc.EditedClone()

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	newToolchains, err := collectIDObjectResults(ctx, dag, args.Toolchains)
	if err != nil {
		return nil, fmt.Errorf("failed to load module source toolchains from ids: %w", err)
	}

	configToolchains := make([]*modules.ModuleConfigDependency, len(newToolchains))
	for i, toolchain := range newToolchains {
		depCfg, err := s.moduleConfigDependencyForRelatedSource(parentSrc, toolchain.Self())
		if err != nil {
			return nil, err
		}
		for _, origToolchain := range parentSrc.ConfigToolchains {
			if origToolchain != nil && origToolchain.Name == depCfg.Name {
				depCfg.Customizations = origToolchain.Customizations
				break
			}
		}
		configToolchains[i] = depCfg
	}
	parentSrc.Toolchains = newToolchains
	parentSrc.ConfigToolchains = configToolchains
	return parentSrc, nil
}

func (s *moduleSourceSchema) moduleSourceWithUpdateToolchains(
	ctx context.Context,
	parentSrc dagql.ObjectResult[*core.ModuleSource],
	args struct {
		Toolchains []string
	},
) (inst dagql.Result[*core.ModuleSource], _ error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	type updateReq struct {
		symbolic string
		version  string
	}
	updateReqs := make(map[updateReq]struct{}, len(args.Toolchains))
	for _, toolchain := range args.Toolchains {
		symbolic, version, _ := strings.Cut(toolchain, "@")
		updateReqs[updateReq{symbolic: symbolic, version: version}] = struct{}{}
	}

	var updatedIDs []core.ModuleSourceID
	for _, cfg := range parentSrc.Self().ConfigToolchains {
		if cfg == nil {
			continue
		}
		matched := false
		for req := range updateReqs {
			if req.symbolic != cfg.Name && req.symbolic != cfg.Source {
				continue
			}
			matched = true
			delete(updateReqs, req)
			if !workspace.IsLocalRef(cfg.Source, cfg.Pin) {
				refString := cfg.Source
				if req.version != "" {
					refString = replaceModuleRefVersion(refString, req.version)
				}
				var updated dagql.ObjectResult[*core.ModuleSource]
				if err := dag.Select(ctx, dag.Root(), &updated,
					dagql.Selector{
						Field: "moduleSource",
						Args: []dagql.NamedInput{
							{Name: "refString", Value: dagql.String(refString)},
						},
					},
				); err != nil {
					return inst, fmt.Errorf("failed to load updated toolchain %q: %w", cfg.Name, err)
				}
				updatedID, err := updated.ID()
				if err != nil {
					return inst, fmt.Errorf("failed to get updated toolchain %q ID: %w", cfg.Name, err)
				}
				updatedIDs = append(updatedIDs, dagql.NewID[*core.ModuleSource](updatedID))
				break
			}
			return inst, fmt.Errorf("updating local toolchains is not supported")
		}
		if !matched {
			var existing dagql.ObjectResult[*core.ModuleSource]
			sourceArgs := []dagql.NamedInput{{Name: "refString", Value: dagql.String(cfg.Source)}}
			if cfg.Pin != "" {
				sourceArgs = append(sourceArgs, dagql.NamedInput{Name: "refPin", Value: dagql.String(cfg.Pin)})
			}
			if err := dag.Select(ctx, dag.Root(), &existing,
				dagql.Selector{Field: "moduleSource", Args: sourceArgs},
			); err != nil {
				return inst, fmt.Errorf("failed to load existing toolchain %q: %w", cfg.Name, err)
			}
			existingID, err := existing.ID()
			if err != nil {
				return inst, fmt.Errorf("failed to get existing toolchain %q ID: %w", cfg.Name, err)
			}
			updatedIDs = append(updatedIDs, dagql.NewID[*core.ModuleSource](existingID))
		}
	}
	if len(updateReqs) > 0 {
		items := make([]string, 0, len(updateReqs))
		for req := range updateReqs {
			items = append(items, req.symbolic)
		}
		sort.Strings(items)
		return inst, fmt.Errorf("toolchain %q was requested to be updated, but it is not found in the toolchains list", strings.Join(items, ","))
	}

	err = dag.Select(ctx, parentSrc, &inst,
		dagql.Selector{
			Field: "withToolchains",
			Args: []dagql.NamedInput{{
				Name:  "toolchains",
				Value: dagql.ArrayInput[core.ModuleSourceID](updatedIDs),
			}},
		},
	)
	return inst, err
}

func (s *moduleSourceSchema) moduleSourceWithoutToolchains(
	ctx context.Context,
	parentSrc *core.ModuleSource,
	args struct {
		Toolchains []string
	},
) (*core.ModuleSource, error) {
	parentSrc = parentSrc.EditedClone()
	if len(args.Toolchains) == 0 {
		return parentSrc, nil
	}

	filteredToolchains := make([]dagql.ObjectResult[*core.ModuleSource], 0, len(parentSrc.Toolchains))
	filteredConfig := make([]*modules.ModuleConfigDependency, 0, len(parentSrc.ConfigToolchains))
	for i, cfg := range parentSrc.ConfigToolchains {
		if cfg == nil {
			continue
		}
		remove := false
		for _, removeArg := range args.Toolchains {
			argSymbolic, _, _ := strings.Cut(removeArg, "@")
			if argSymbolic == cfg.Name || argSymbolic == cfg.Source {
				remove = true
				break
			}
		}
		if remove {
			continue
		}
		filteredConfig = append(filteredConfig, cfg)
		if i < len(parentSrc.Toolchains) {
			filteredToolchains = append(filteredToolchains, parentSrc.Toolchains[i])
		}
	}
	parentSrc.ConfigToolchains = filteredConfig
	parentSrc.Toolchains = filteredToolchains
	return parentSrc, nil
}

func (s *moduleSourceSchema) moduleSourceWithoutBlueprint(
	ctx context.Context,
	parentSrc *core.ModuleSource,
	args struct{},
) (*core.ModuleSource, error) {
	parentSrc = parentSrc.EditedClone()
	parentSrc.Blueprint = dagql.ObjectResult[*core.ModuleSource]{}
	parentSrc.ConfigBlueprint = nil
	return parentSrc, nil
}

func (s *moduleSourceSchema) moduleSourceWithUpdateBlueprint(
	ctx context.Context,
	parentSrc dagql.ObjectResult[*core.ModuleSource],
	args struct{},
) (inst dagql.Result[*core.ModuleSource], _ error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	if parentSrc.Self().ConfigBlueprint == nil {
		return parentSrc.Result, nil
	}

	cfg := parentSrc.Self().ConfigBlueprint
	if workspace.IsLocalRef(cfg.Source, cfg.Pin) {
		return parentSrc.Result, nil
	}

	var bpUpdated dagql.ObjectResult[*core.ModuleSource]
	err = dag.Select(ctx, dag.Root(), &bpUpdated,
		dagql.Selector{
			Field: "moduleSource",
			Args: []dagql.NamedInput{
				{Name: "refString", Value: dagql.String(cfg.Source)},
			},
		},
	)
	if err != nil {
		return inst, fmt.Errorf("failed to load updated blueprint: %w", err)
	}

	// Set the updated blueprint on the parent source
	bpUpdatedID, err := bpUpdated.ID()
	if err != nil {
		return inst, fmt.Errorf("failed to get updated blueprint ID: %w", err)
	}
	err = dag.Select(ctx, parentSrc, &inst,
		dagql.Selector{
			Field: "withBlueprint",
			Args: []dagql.NamedInput{{
				Name:  "blueprint",
				Value: dagql.NewID[*core.ModuleSource](bpUpdatedID),
			}},
		},
	)
	return inst, err
}

func (s *moduleSourceSchema) moduleSourceWithExperimentalFeatures(
	_ context.Context,
	parentSrc *core.ModuleSource,
	args struct {
		Features []core.ModuleSourceExperimentalFeature
	},
) (*core.ModuleSource, error) {
	if parentSrc.SDK == nil {
		return nil, fmt.Errorf("module source has no SDK")
	}
	tmpSrc := parentSrc.EditedClone()
	if len(args.Features) > 0 {
		if tmpSrc.SDK.Experimental == nil {
			tmpSrc.SDK.Experimental = make(map[string]bool)
		}
		for _, feature := range args.Features {
			tmpSrc.SDK.Experimental[feature.String()] = true
		}
	}
	return tmpSrc, nil
}

func (s *moduleSourceSchema) moduleSourceWithoutExperimentalFeatures(
	_ context.Context,
	parentSrc *core.ModuleSource,
	args struct {
		Features []core.ModuleSourceExperimentalFeature
	},
) (*core.ModuleSource, error) {
	if parentSrc.SDK == nil {
		return nil, fmt.Errorf("module source has no SDK")
	}
	tmpSrc := parentSrc.EditedClone()
	if len(args.Features) > 0 {
		if tmpSrc.SDK.Experimental == nil {
			tmpSrc.SDK.Experimental = make(map[string]bool)
		}
		for _, feature := range args.Features {
			tmpSrc.SDK.Experimental[feature.String()] = false
		}
	} else {
		tmpSrc.SDK.Experimental = make(map[string]bool)
	}
	return tmpSrc, nil
}

func (s *moduleSourceSchema) moduleSourceWithUpdateDependencies(
	ctx context.Context,
	parentSrc dagql.ObjectResult[*core.ModuleSource],
	args struct {
		Dependencies []string
	},
) (inst dagql.Result[*core.ModuleSource], _ error) {
	accessor := moduleRelationTypeAccessor{typ: core.ModuleRelationTypeDependency}
	newUpdatedArgs, err := s.moduleSourceUpdateItems(ctx, parentSrc, args.Dependencies, accessor)
	if err != nil {
		return inst, err
	}

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	err = dag.Select(ctx, parentSrc, &inst,
		dagql.Selector{
			Field: "withDependencies",
			Args: []dagql.NamedInput{{
				Name:  "dependencies",
				Value: dagql.ArrayInput[core.ModuleSourceID](newUpdatedArgs),
			}},
		},
	)
	return inst, err
}

func (s *moduleSourceSchema) moduleSourceWithoutDependencies(
	ctx context.Context,
	parentSrc *core.ModuleSource,
	args struct {
		Dependencies []string
	},
) (*core.ModuleSource, error) {
	accessor := moduleRelationTypeAccessor{typ: core.ModuleRelationTypeDependency}
	return s.moduleSourceRemoveItems(ctx, parentSrc, args.Dependencies, accessor)
}

// loadModuleSourceConfig builds the module config from the in-memory
// ModuleSource and validates that the resulting engine version is loadable by
// the running engine. Use buildModuleConfig directly to obtain the config
// without that validation (e.g. when only persisting a declared engine version
// requirement via updatedConfigDirectory).
func (s *moduleSourceSchema) loadModuleSourceConfig(
	src *core.ModuleSource,
) (*modules.ModuleConfigWithUserFields, error) {
	modCfg, err := s.buildModuleConfig(src)
	if err != nil {
		return nil, err
	}

	// A manifest v2 module's engine version comes from the dang.toml governing
	// its entrypoint rather than from the manifest, so check it on the source.
	engineVersion := modCfg.EngineVersion
	if src.Entrypoint != nil || src.NativeManifest {
		engineVersion = src.EngineVersion
	}

	// Check version compatibility.
	if !engine.CheckVersionCompatibility(engineVersion, engine.MinimumModuleVersion) {
		return nil, fmt.Errorf("module requires dagger %s, but support for that version has been removed", engineVersion)
	}
	if !engine.CheckMaxVersionCompatibility(engineVersion, engine.BaseVersion(engine.Version)) {
		return nil, fmt.Errorf("module requires dagger %s, but you have %s", engineVersion, engine.Version)
	}

	return modCfg, nil
}

// buildModuleConfig converts the in-memory ModuleSource into a serializable
// ModuleConfigWithUserFields. It does NOT validate the engine version against
// the running engine — callers that need to write the config without loading
// the module (e.g. declaring a required engine version newer than what they
// currently run) use this directly. loadModuleSourceConfig is the validating
// wrapper used by runGeneratedContext and other load/serve paths.
func (s *moduleSourceSchema) buildModuleConfig(
	src *core.ModuleSource,
) (*modules.ModuleConfigWithUserFields, error) {
	if src.Entrypoint != nil || src.NativeManifest {
		// A version 2 manifest has no include to write: it ignores one, and a
		// fat manifest's include, like its other pre-v2 fields, is not written.
		// Its own dependencies stay: the entrypoint calls them, so a module that
		// loads this manifest type-checks the entrypoint against them before it
		// runs sources. The others in src.Dependencies come from elsewhere and
		// are not the manifest's to list.
		cfg := &modules.ModuleConfigWithUserFields{
			ModuleConfig: modules.ModuleConfig{
				Name:           src.ModuleOriginalName,
				Entrypoint:     src.Entrypoint,
				Dependencies:   slices.Clone(src.ManifestDependencies),
				NativeManifest: src.NativeManifest,
			},
		}
		return cfg, nil
	}

	// construct the module config based on any config read during load and any settings changed via with* APIs
	modCfg := &modules.ModuleConfigWithUserFields{
		ModuleConfigUserFields: src.ModuleConfigUserFields,
		ModuleConfig: modules.ModuleConfig{
			Name:          src.ModuleOriginalName,
			EngineVersion: cmp.Or(src.EngineVersionOverride, src.ConfigEngineVersion, src.EngineVersion),
			Include:       src.IncludePaths,
			Codegen:       src.CodegenConfig,
			Clients:       src.ConfigClients,
		},
	}

	if src.ConfigDisableDefaultFunctionCaching != nil {
		modCfg.DisableDefaultFunctionCaching = ptr(*src.ConfigDisableDefaultFunctionCaching)
	} else if src.ConfigEngineVersion == "" && src.DisableDefaultFunctionCaching {
		// Compatibility for sources constructed without captured config.
		modCfg.DisableDefaultFunctionCaching = ptr(true)
	}

	if src.SDK != nil {
		modCfg.SDK = &modules.SDK{
			Source:       src.SDK.Source,
			Debug:        src.SDK.Debug,        //nolint:staticcheck // deprecated; written back for legacy JSON config compat
			Config:       src.SDK.Config,       //nolint:staticcheck // deprecated; written back for legacy JSON config compat
			Experimental: src.SDK.Experimental, //nolint:staticcheck // deprecated; written back for legacy JSON config compat
		}
	}

	format := modules.ConfigFormatForFilename(moduleSourceConfigFilename(src))
	if format == modules.ConfigFormatLegacy && src.ConfigBlueprint != nil {
		modCfg.Blueprint = src.ConfigBlueprint
	}
	if format == modules.ConfigFormatLegacy {
		modCfg.Toolchains = src.ConfigToolchains
	}

	// Load the module config source based on sourcePath.
	switch src.SourceSubpath {
	case "":
		// leave unset
	default:
		var err error
		modCfg.Source, err = pathutil.LexicalRelativePath(
			filepath.Join("/", src.SourceRootSubpath),
			filepath.Join("/", src.SourceSubpath),
		)
		if err != nil {
			return nil, fmt.Errorf("failed to get relative path from source root to source: %w", err)
		}
		// if source is ".", leave it unset in the module config as that's the default
		if modCfg.Source == "." {
			modCfg.Source = ""
		}
	}

	// Load configuration for each dependencies.
	modCfg.Dependencies = make([]*modules.ModuleConfigDependency, len(src.Dependencies))
	for i, depSrc := range src.Dependencies {
		depCfg, err := s.moduleConfigDependencyForRelatedSource(src, depSrc.Self())
		if err != nil {
			return nil, err
		}
		modCfg.Dependencies[i] = depCfg
	}

	return modCfg, nil
}

func isSelfCallsEnabled(src dagql.ObjectResult[*core.ModuleSource]) bool {
	return src.Self().SelfCallsEnabled()
}

// ignoresGeneratedPath reports whether an ignore entry points at or inside a
// VCS-generated path, e.g. ignore "/sdk" against generated "sdk/**".
func ignoresGeneratedPath(ignore string, generated []string) bool {
	ignore = strings.TrimPrefix(ignore, "/")
	for _, gen := range generated {
		gen = strings.TrimPrefix(gen, "/")
		gen = strings.TrimSuffix(gen, "/**")
		if ignore == gen || strings.HasPrefix(ignore, gen+"/") {
			return true
		}
	}
	return false
}

// runSDKCodegen runs the SDK's code generator for srcInst. When preloadedDeps
// is non-nil (e.g. the already-loaded dependency DAG of a running module), it
// is used directly instead of re-resolving the module's declared dependencies;
// re-resolution requires network access and, for private git dependencies,
// credentials that module runtime code does not necessarily hold.
func (s *moduleSourceSchema) runSDKCodegen(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	preloadedDeps *core.SchemaBuilder,
) (*core.GeneratedCode, error) {
	deps := preloadedDeps
	if deps == nil {
		var err error
		// The module's own code is generated against the module's schema,
		// which an entrypoint's own dependencies don't feed.
		deps, _, err = s.loadDependencyModules(ctx, srcInst, srcInst)
		if err != nil {
			return nil, fmt.Errorf("failed to load dependencies as modules: %w", err)
		}
	}

	generatedCodeImpl, ok := srcInst.Self().SDKImpl.AsCodeGenerator()
	if !ok {
		return nil, ErrSDKCodegenNotImplemented{SDK: srcInst.Self().SDK.Source}
	}

	generatedCode, err := generatedCodeImpl.Codegen(ctx, deps, srcInst)
	if err != nil {
		return nil, fmt.Errorf("failed to generate code: %w", err)
	}
	return generatedCode, nil
}

func (s *moduleSourceSchema) runCodegen(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	preloadedDeps *core.SchemaBuilder,
) (res dagql.ObjectResult[*core.Directory], _ error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get current dag: %w", err)
	}

	// run codegen to get the generated context directory
	generatedCode, err := s.runSDKCodegen(ctx, srcInst, preloadedDeps)
	if err != nil {
		return res, err
	}
	genDirInst := generatedCode.Code

	// update .gitattributes in the generated context directory
	if len(generatedCode.VCSGeneratedPaths) > 0 {
		gitAttrsPath := filepath.Join(srcInst.Self().SourceSubpath, ".gitattributes")
		gitAttrsContents, err := optionalFileContents(ctx, dag, srcInst.Self().ContextDirectory, gitAttrsPath)
		if err != nil {
			return res, fmt.Errorf("failed to get git attributes file contents: %w", err)
		}
		if len(gitAttrsContents) > 0 && !bytes.HasSuffix(gitAttrsContents, []byte("\n")) {
			gitAttrsContents = append(gitAttrsContents, []byte("\n")...)
		}
		for _, fileName := range generatedCode.VCSGeneratedPaths {
			if bytes.Contains(gitAttrsContents, []byte(fileName)) {
				// already has some config for the file
				continue
			}
			fileName := strings.TrimPrefix(fileName, "/")
			gitAttrsContents = append(gitAttrsContents,
				fmt.Appendf(nil, "/%s linguist-generated\n", fileName)...,
			)
		}

		err = dag.Select(ctx, genDirInst, &genDirInst,
			dagql.Selector{
				Field: "withNewFile",
				Args: []dagql.NamedInput{
					{Name: "path", Value: dagql.String(gitAttrsPath)},
					{Name: "contents", Value: dagql.String(gitAttrsContents)},
					{Name: "permissions", Value: dagql.Int(0o600)},
				},
			},
		)
		if err != nil {
			return res, fmt.Errorf("failed to add vcs generated file: %w", err)
		}
	}

	// update .gitignore in the generated context directory
	writeGitignore := true // default to true if not set
	if srcInst.Self().CodegenConfig != nil && srcInst.Self().CodegenConfig.AutomaticGitignore != nil {
		writeGitignore = *srcInst.Self().CodegenConfig.AutomaticGitignore
	}
	vcsIgnoredPaths := generatedCode.VCSIgnoredPaths
	if srcInst.Self().ConfigFilename == modules.Filename {
		// toml modules build from committed generated files: gitignoring them
		// would filter them out of the local module context.
		vcsIgnoredPaths = slices.DeleteFunc(slices.Clone(vcsIgnoredPaths), func(ignore string) bool {
			return ignoresGeneratedPath(ignore, generatedCode.VCSGeneratedPaths)
		})
	}
	if writeGitignore && len(vcsIgnoredPaths) > 0 {
		gitIgnorePath := filepath.Join(srcInst.Self().SourceSubpath, ".gitignore")
		gitIgnoreContents, err := optionalFileContents(ctx, dag, srcInst.Self().ContextDirectory, gitIgnorePath)
		if err != nil {
			return res, fmt.Errorf("failed to get .gitignore file contents: %w", err)
		}
		if len(gitIgnoreContents) > 0 && !bytes.HasSuffix(gitIgnoreContents, []byte("\n")) {
			gitIgnoreContents = append(gitIgnoreContents, []byte("\n")...)
		}
		for _, fileName := range vcsIgnoredPaths {
			if bytes.Contains(gitIgnoreContents, []byte(fileName)) {
				continue
			}
			fileName := strings.TrimPrefix(fileName, "/")
			gitIgnoreContents = append(gitIgnoreContents,
				fmt.Appendf(nil, "/%s\n", fileName)...,
			)
		}

		err = dag.Select(ctx, genDirInst, &genDirInst,
			dagql.Selector{
				Field: "withNewFile",
				Args: []dagql.NamedInput{
					{Name: "path", Value: dagql.String(gitIgnorePath)},
					{Name: "contents", Value: dagql.String(gitIgnoreContents)},
					{Name: "permissions", Value: dagql.Int(0o600)},
				},
			},
		)
		if err != nil {
			return res, fmt.Errorf("failed to add vcs ignore file: %w", err)
		}
	}

	return genDirInst, nil
}

func (s *moduleSourceSchema) runClientGenerator(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	genDirInst dagql.ObjectResult[*core.Directory],
	clientGeneratorConfig *modules.ModuleConfigClient,
) (dagql.ObjectResult[*core.Directory], error) {
	src := srcInst.Self()

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return genDirInst, err
	}
	dag, err := query.Server.Server(ctx)
	if err != nil {
		return genDirInst, fmt.Errorf("failed to get dag server: %w", err)
	}

	sdk, err := sdk.NewLoader().SDKForModule(
		ctx,
		query,
		&core.SDKConfig{
			Source: clientGeneratorConfig.Generator,
		},
		src,
	)
	if err != nil {
		return genDirInst, fmt.Errorf("failed to load generator module %s: %w", clientGeneratorConfig.Generator, err)
	}

	clientGeneratorImpl, ok := sdk.AsClientGenerator()
	if !ok {
		if srcInst.Self() == nil || srcInst.Self().SDK == nil {
			return genDirInst, fmt.Errorf("module source has no SDK configured")
		}
		return genDirInst, ErrSDKClientGeneratorNotImplemented{SDK: srcInst.Self().SDK.Source}
	}

	requiredClientGenerationFiles, err := clientGeneratorImpl.RequiredClientGenerationFiles(ctx)
	if err != nil {
		return genDirInst, fmt.Errorf("failed to get required client generation files: %w", err)
	}

	// Add extra files required to correctly generate the client if there are any.
	var source dagql.ObjectResult[*core.ModuleSource]
	err = dag.Select(ctx, srcInst, &source, dagql.Selector{
		Field: "withIncludes",
		Args: []dagql.NamedInput{
			{
				Name:  "patterns",
				Value: dagql.ArrayInput[dagql.String](requiredClientGenerationFiles),
			},
		},
	})
	if err != nil {
		return genDirInst, fmt.Errorf("failed to add module source required files: %w", err)
	}

	// The client's schema comes from loading the module, which for a
	// dagger-module.toml module means building it from its committed generated
	// files. Those are exactly what the codegen step just wrote into genDirInst
	// — and, on a first `dagger generate`, exactly what the original source
	// still lacks. Load the module from the generated context, not the
	// original one, so client generation follows codegen instead of failing
	// with "generated file is missing; run `dagger generate`" from inside
	// `dagger generate` itself.
	schemaSrc, err := s.generatedModuleSource(ctx, dag, srcInst, genDirInst)
	if err != nil {
		return genDirInst, fmt.Errorf("failed to load generated module source for client generation: %w", err)
	}
	schemaJSONFile, err := s.clientSchemaIntrospectionJSONFile(ctx, dag, schemaSrc, schemaSrc.Self().EngineVersion)
	if err != nil {
		return genDirInst, fmt.Errorf("failed to get schema for client generation: %w", err)
	}

	generatedClientDir, err := clientGeneratorImpl.GenerateClient(
		ctx,
		source,
		schemaJSONFile,
		clientGeneratorConfig.Directory,
	)
	if err != nil {
		return genDirInst, fmt.Errorf("failed to generate clients: %w", err)
	}
	generatedClientDirID, err := generatedClientDir.ID()
	if err != nil {
		return genDirInst, fmt.Errorf("failed to get generated client directory ID: %w", err)
	}

	// Merge the generated client to the current generated instance
	err = dag.Select(ctx, genDirInst, &genDirInst,
		dagql.Selector{
			Field: "withDirectory",
			Args: []dagql.NamedInput{
				{
					Name:  "path",
					Value: dagql.String("/"),
				},
				{
					Name:  "source",
					Value: dagql.NewID[*core.Directory](generatedClientDirID),
				},
			},
		})
	if err != nil {
		return genDirInst, fmt.Errorf("failed to add client generated to generated directory: %w", err)
	}

	return genDirInst, nil
}

// generatedModuleSource re-loads srcInst from genDirInst — its context
// directory with the run's generated files applied — at the same source root,
// so consumers that need the module built (client schema introspection) see
// the freshly generated code. A source without an SDK has no codegen output to
// pick up and is returned as-is.
func (s *moduleSourceSchema) generatedModuleSource(
	ctx context.Context,
	dag *dagql.Server,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	genDirInst dagql.ObjectResult[*core.Directory],
) (dagql.ObjectResult[*core.ModuleSource], error) {
	src := srcInst.Self()
	if src.SDK == nil || src.SDK.Source == "" {
		return srcInst, nil
	}
	var generatedSrc dagql.ObjectResult[*core.ModuleSource]
	if err := dag.Select(ctx, genDirInst, &generatedSrc, dagql.Selector{
		Field: "asModuleSource",
		Args: []dagql.NamedInput{
			{Name: "sourceRootPath", Value: dagql.String(filepath.ToSlash(src.SourceRootSubpath))},
		},
	}); err != nil {
		return srcInst, err
	}
	return generatedSrc, nil
}

// runGeneratedContext runs codegen, client generation, and module config writing for the given
// module source, returning the original context directory and the fully-generated context
// directory. Callers can use these two directories to produce either a diff or a Changeset.
func (s *moduleSourceSchema) runGeneratedContext(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	preloadedDeps *core.SchemaBuilder,
) (originalCtxDir dagql.ObjectResult[*core.Directory], genDirInst dagql.ObjectResult[*core.Directory], _ error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return originalCtxDir, genDirInst, fmt.Errorf("failed to get dag server: %w", err)
	}

	modCfg, err := s.loadModuleSourceConfig(srcInst.Self())
	if err != nil {
		return originalCtxDir, genDirInst, fmt.Errorf("failed to load module source config: %w", err)
	}

	originalCtxDir = srcInst.Self().ContextDirectory

	// run codegen too if we have a name and SDK
	genDirInst = originalCtxDir
	if modCfg.Name != "" && modCfg.SDK != nil && modCfg.SDK.Source != "" {
		updatedGenDirInst, err := s.runCodegen(ctx, srcInst, preloadedDeps)
		var missingImplErr ErrSDKCodegenNotImplemented
		if err != nil && !errors.As(err, &missingImplErr) {
			return originalCtxDir, genDirInst, fmt.Errorf("failed to run codegen: %w", err)
		}
		if err == nil {
			genDirInst = updatedGenDirInst
		}
	}

	// Generate clients
	for _, client := range modCfg.Clients {
		genDirInst, err = s.runClientGenerator(ctx, srcInst, genDirInst, client)
		if err != nil {
			return originalCtxDir, genDirInst, fmt.Errorf("failed to generate client %s: %w", client.Generator, err)
		}
	}

	// write the module config to the generated context directory
	genDirInst, err = writeModuleConfigToContextDir(ctx, dag, srcInst.Self(), genDirInst, modCfg)
	if err != nil {
		return originalCtxDir, genDirInst, fmt.Errorf("failed to add updated module config to context dir: %w", err)
	}

	return originalCtxDir, genDirInst, nil
}

// writeModuleConfigToContextDir adds the module's config file to ctxDir, using
// the source's declared on-disk filename (dagger-module.toml or legacy
// dagger.json) and the matching encoding. Single helper so both the codegen
// and updated-config write paths agree on filename + format and route through
// the same marshaller (modules.MarshalModuleConfigForFilename). When format
// preservation is added for module configs, hook it in here — the same way
// workspace.UpdateConfigBytes layers neontoml-based preservation on top of a
// plain marshal in the workspace path.
func writeModuleConfigToContextDir(
	ctx context.Context,
	dag *dagql.Server,
	src *core.ModuleSource,
	ctxDir dagql.ObjectResult[*core.Directory],
	modCfg *modules.ModuleConfigWithUserFields,
) (dagql.ObjectResult[*core.Directory], error) {
	configFilename := moduleSourceConfigFilename(src)
	modCfgBytes, err := modules.MarshalModuleConfigForFilename(modCfg, configFilename)
	if err != nil {
		return ctxDir, fmt.Errorf("encode module config: %w", err)
	}
	modCfgPath := filepath.Join(src.SourceRootSubpath, configFilename)
	var updated dagql.ObjectResult[*core.Directory]
	err = dag.Select(ctx, ctxDir, &updated,
		dagql.Selector{
			Field: "withNewFile",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String(modCfgPath)},
				{Name: "contents", Value: dagql.String(modCfgBytes)},
				{Name: "permissions", Value: dagql.Int(0o644)},
			},
		},
	)
	if err != nil {
		return ctxDir, fmt.Errorf("write module config %q: %w", modCfgPath, err)
	}
	return updated, nil
}

func (s *moduleSourceSchema) moduleSourceGeneratedContextDirectory(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	args struct{},
) (res dagql.ObjectResult[*core.Directory], _ error) {
	return s.generatedContextDiff(ctx, srcInst, nil)
}

// generatedContextDiff runs the generated context for srcInst and returns the
// diff of the generated files relative to the original context directory. When
// preloadedDeps is non-nil it is used instead of re-resolving the module's
// declared dependencies (see runSDKCodegen).
func (s *moduleSourceSchema) generatedContextDiff(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	preloadedDeps *core.SchemaBuilder,
) (res dagql.ObjectResult[*core.Directory], _ error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get dag server: %w", err)
	}

	originalCtxDir, genDirInst, err := s.runGeneratedContext(ctx, srcInst, preloadedDeps)
	if err != nil {
		return res, err
	}
	genDirInstID, err := genDirInst.ID()
	if err != nil {
		return res, fmt.Errorf("failed to get generated context directory ID: %w", err)
	}

	// return just the diff of what we generated relative to the original context directory
	err = dag.Select(ctx, originalCtxDir, &res,
		dagql.Selector{
			Field: "diff",
			Args: []dagql.NamedInput{
				{Name: "other", Value: dagql.NewID[*core.Directory](genDirInstID)},
			},
		},
	)
	if err != nil {
		return res, fmt.Errorf("failed to get context dir diff: %w", err)
	}

	return res, nil
}

// moduleSourceUpdatedConfigDirectory returns the source's context directory
// with an updated dagger.json reflecting any in-memory edits applied via with*
// APIs, as a diff relative to the original context directory. Unlike
// generatedContextDirectory it does NOT run codegen and does NOT validate the
// engine version against the running engine, so it can be used to declare an
// engine version newer than the running engine (the load/serve check at
// moduleSourceAsModule still validates the use of such a module).
func (s *moduleSourceSchema) moduleSourceUpdatedConfigDirectory(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	args struct{},
) (res dagql.ObjectResult[*core.Directory], _ error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get dag server: %w", err)
	}

	modCfg, err := s.buildModuleConfig(srcInst.Self())
	if err != nil {
		return res, fmt.Errorf("failed to build module source config: %w", err)
	}

	originalCtxDir := srcInst.Self().ContextDirectory
	updatedCtxDir, err := writeModuleConfigToContextDir(ctx, dag, srcInst.Self(), originalCtxDir, modCfg)
	if err != nil {
		return res, fmt.Errorf("failed to apply updated module config: %w", err)
	}

	updatedCtxDirID, err := updatedCtxDir.ID()
	if err != nil {
		return res, fmt.Errorf("failed to get updated context directory ID: %w", err)
	}

	// Return just the diff so the caller's Export only writes dagger.json.
	err = dag.Select(ctx, originalCtxDir, &res,
		dagql.Selector{
			Field: "diff",
			Args: []dagql.NamedInput{
				{Name: "other", Value: dagql.NewID[*core.Directory](updatedCtxDirID)},
			},
		},
	)
	if err != nil {
		return res, fmt.Errorf("failed to get context dir diff: %w", err)
	}

	return res, nil
}

func (s *moduleSourceSchema) moduleSourceGeneratedContextChangeset(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	args struct{},
) (res dagql.ObjectResult[*core.Changeset], _ error) {
	// ModuleSource has no workspace cwd of its own. Callers that need paths
	// relative to a cwd apply these generated files to a Workspace, then call
	// Workspace.changes with the workspace they started from.
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, fmt.Errorf("failed to get dag server: %w", err)
	}

	originalCtxDir, genDirInst, err := s.runGeneratedContext(ctx, srcInst, nil)
	if err != nil {
		return res, err
	}
	originalCtxDirID, err := originalCtxDir.ID()
	if err != nil {
		return res, fmt.Errorf("failed to get original context directory ID: %w", err)
	}

	// Codegen may return a filtered context containing only the module and its
	// dependencies. Compute its directory diff first, then apply that diff to
	// the original context before constructing the Changeset. Diffing the
	// filtered context directly against the original would incorrectly report
	// every unrelated workspace path as removed.
	var generatedDiff dagql.ObjectResult[*core.Directory]
	genDirInstID, err := genDirInst.ID()
	if err != nil {
		return res, fmt.Errorf("failed to get generated context directory ID: %w", err)
	}
	if err := dag.Select(ctx, originalCtxDir, &generatedDiff,
		dagql.Selector{
			Field: "diff",
			Args: []dagql.NamedInput{
				{Name: "other", Value: dagql.NewID[*core.Directory](genDirInstID)},
			},
		},
	); err != nil {
		return res, fmt.Errorf("failed to compute generated context diff: %w", err)
	}
	generatedDiffID, err := generatedDiff.ID()
	if err != nil {
		return res, fmt.Errorf("failed to get generated context diff ID: %w", err)
	}
	var updatedCtxDir dagql.ObjectResult[*core.Directory]
	if err := dag.Select(ctx, originalCtxDir, &updatedCtxDir,
		dagql.Selector{
			Field: "withDirectory",
			Args: []dagql.NamedInput{
				{Name: "path", Value: dagql.String("/")},
				{Name: "source", Value: dagql.NewID[*core.Directory](generatedDiffID)},
			},
		},
	); err != nil {
		return res, fmt.Errorf("failed to apply generated context diff: %w", err)
	}

	// Build the changeset from the full original context to the context with
	// only the generated diff applied.
	if err := dag.Select(ctx, updatedCtxDir, &res,
		dagql.Selector{
			Field: "changes",
			Args: []dagql.NamedInput{
				{Name: "from", Value: dagql.NewID[*core.Directory](originalCtxDirID)},
			},
		},
	); err != nil {
		return res, fmt.Errorf("failed to compute changeset: %w", err)
	}
	return res, nil
}

func (s *moduleSourceSchema) moduleSourceGenerate(
	ctx context.Context,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	args struct {
		Workspace dagql.ID[*core.Workspace]
	},
) (res dagql.ObjectResult[*core.Workspace], _ error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return res, err
	}
	workspace, err := args.Workspace.Load(ctx, dag)
	if err != nil {
		return res, fmt.Errorf("load generation workspace: %w", err)
	}

	generated, err := s.moduleSourceGeneratedContextChangeset(ctx, srcInst, struct{}{})
	if err != nil {
		return res, err
	}
	return (&workspaceSchema{}).workspaceWithChangeset(ctx, workspace, generated)
}

func (s *moduleSourceSchema) runModuleDefInSDK(ctx context.Context, mod *core.Module) (*core.Module, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	mod = mod.Clone()
	src := mod.Source.Value

	modName := src.Self().ModuleName

	runtimeImpl, ok := src.Self().SDKImpl.AsRuntime()
	if !ok {
		return nil, ErrSDKRuntimeNotImplemented{SDK: src.Self().SDK.Source}
	}

	var initialized *core.Module

	typeDefsImpl, typeDefsEnabled := src.Self().SDKImpl.AsModuleTypes()
	if forSource, ok := typeDefsImpl.(core.ModuleTypesForSource); typeDefsEnabled && ok {
		typeDefsEnabled, err = forSource.ReportsModuleTypes(ctx, src)
		if err != nil {
			return nil, err
		}
	}
	if typeDefsEnabled {
		resultInst, terr := s.moduleTypesDefinition(ctx, dag, mod)
		switch {
		case errors.Is(terr, core.ErrStaleSDKCapability):
			// The source was persisted before its SDK dropped moduleTypes (the
			// Go SDK now discovers types via its runtime); take the runtime
			// path the capability-less SDK would have taken.
			typeDefsEnabled = false
		case errors.Is(terr, core.ErrModuleTypesNeedRuntime):
			typeDefsEnabled = false
		case terr != nil:
			return nil, terr
		default:
			initialized = resultInst.Self()
			mod.Definition = dagql.NonNull(resultInst)
		}
	}
	if !typeDefsEnabled {
		initialized, err = s.moduleDefViaRuntime(ctx, dag, mod, runtimeImpl)
		if err != nil {
			return nil, err
		}
	}

	// update the module's types with what was returned from the call above
	mod.Description = initialized.Description
	if mod.Definition.Valid {
		// A cached definition is namespaced into the module through its own
		// cached field, so each new client reuses the namespaced typedefs.
		namespaced, err := s.namespacedDefinition(ctx, dag, mod)
		if err != nil {
			return nil, err
		}
		mod.ObjectDefs = slices.Clone(namespaced.Self().ObjectDefs)
		mod.InterfaceDefs = slices.Clone(namespaced.Self().InterfaceDefs)
		mod.EnumDefs = slices.Clone(namespaced.Self().EnumDefs)
	} else {
		mod, err = withNamespacedDefinition(ctx, mod, initialized, modName)
		if err != nil {
			return nil, err
		}
	}

	if typeDefsEnabled && isSelfCallsEnabled(src) && !sdk.GeneratorMergesOwnTypes(src.Self().SDK.Source) {
		mod.IncludeSelfInDeps = true
	}

	// Verify if lazy loading is disabled ; if so, load the runtime eagerly.
	clientMetadata, err := engine.ClientMetadataFromContext(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get client metadata: %w", err)
	}

	if clientMetadata.EagerRuntime {
		if !mod.Runtime.Valid {
			runtimeDeps := mod.SDKDeps()
			if mod.IncludeSelfInDeps {
				// This eager runtime path happens before the final asModule result exists,
				// so we localize the self-call special case to just this runtime load by
				// using a temporary attached synthetic self module. The final returned
				// module gets its real attached self dep later during AttachDependencyResults.
				selfInst, err := sdk.ScopeModuleForSDKOperation(ctx, mod, "eagerRuntimeSelfDeps", dag)
				if err != nil {
					return nil, fmt.Errorf("failed to create temporary self module for eager runtime: %w", err)
				}
				runtimeDeps = runtimeDeps.Append(core.NewUserMod(selfInst))
			}
			runtime, err := runtimeImpl.Runtime(ctx, runtimeDeps, src)
			if err != nil {
				return nil, err
			}
			ctr, ok := runtime.AsContainer()
			if !ok {
				return mod, nil
			}
			mod.Runtime = dagql.NonNull(ctr)
		}

		// Force load the runtime to fill the cache (only for container-based
		// runtimes). This also covers a runtime selected before a cached
		// definition: the definition hit skipped the exec that used to
		// evaluate the runtime, and an eager client still wants it filled.
		// It gets the parts a function call's exec over the runtime mounts
		// (Container.RunParts), not a sync: a sync completes the runtime's
		// operation, which for a runtime another engine ran needs none of
		// its content. The runtime's own exec metadata isn't among them, as
		// no exec over it reads it.
		runtime := mod.Runtime.Value
		if err := evaluateContainerMetadata(ctx, runtime); err != nil {
			return nil, err
		}
		cache, err := dagql.EngineCache(ctx)
		if err != nil {
			return nil, err
		}
		if err := cache.EvaluateParts(ctx, runtime, runtime.Self().RunParts()...); err != nil {
			return nil, err
		}
	}

	return mod, nil
}

// withNamespacedDefinition adds def's objects, interfaces and enums to mod,
// each validated against mod's dependencies and namespaced into mod, then
// patches them. modName names the module in errors.
func withNamespacedDefinition(ctx context.Context, mod, def *core.Module, modName string) (*core.Module, error) {
	var err error
	for _, obj := range def.ObjectDefs {
		slog.ExtraDebug("ObjectDefs", "mod.Name", mod.Name(), "sourceModuleName", obj.Self().AsObject.Value.Self().SourceModuleName, "originalName", obj.Self().AsObject.Value.Self().OriginalName, "name", obj.Self().AsObject.Value.Self().Name)
		mod, err = mod.WithObject(ctx, obj)
		if err != nil {
			return nil, fmt.Errorf("failed to add object to module %q: %w", modName, err)
		}
	}
	for _, iface := range def.InterfaceDefs {
		mod, err = mod.WithInterface(ctx, iface)
		if err != nil {
			return nil, fmt.Errorf("failed to add interface to module %q: %w", modName, err)
		}
	}
	for _, enum := range def.EnumDefs {
		mod, err = mod.WithEnum(ctx, enum)
		if err != nil {
			return nil, fmt.Errorf("failed to add enum to module %q: %w", modName, err)
		}
	}
	if err := mod.Patch(ctx); err != nil {
		return nil, fmt.Errorf("failed to patch module %q: %w", modName, err)
	}
	return mod, nil
}

// moduleNamespacedDefinitionArgs are the identity of a definition namespaced
// into the module it is loaded as. With the receiver, the
// implementation-scoped source, they name everything namespacing reads: the
// definition; the dependencies' introspection schema, which decides which
// types belong to a dependency; the module's name as loaded; the engine
// version its functions are validated against; and the git repository and
// commit that source maps link into, which the scoped source does not
// identify. No per-client input, so a module loaded again by a new client
// reuses the namespaced typedefs.
type moduleNamespacedDefinitionArgs struct {
	Definition        core.ModuleID
	IntrospectionJSON core.FileID `name:"introspectionJson"`
	ModuleName        string
	EngineVersion     string `default:""`
	GitHTMLRepoURL    string `name:"gitHtmlRepoUrl" default:""`
	GitCommit         string `default:""`
}

// moduleNamespacedDefinitionField declares
// ModuleSource._moduleNamespacedDefinition, shared with tests like
// moduleDefinitionField.
func moduleNamespacedDefinitionField(resolver dagql.NodeFuncHandler[*core.ModuleSource, moduleNamespacedDefinitionArgs, dagql.ObjectResult[*core.Module]]) dagql.Field[*core.ModuleSource] {
	return dagql.NodeFunc("_moduleNamespacedDefinition", resolver).
		View(AllVersion).
		IsPersistable().
		Doc(`The module's definition with its typedefs validated, namespaced into the module and patched.`,
			`Keyed on the implementation-scoped source, the definition, the dependencies' introspection schema, the loaded module name, the engine version and the git source that source maps link into, so equivalent loads on different clients and engines share one result.`).
		Args(
			dagql.Arg("definition").Doc(`The module's cached definition.`),
			dagql.Arg("introspectionJson").Doc(`The introspection schema JSON file of the module's dependencies.`),
			dagql.Arg("moduleName").Doc(`The module's name as loaded.`),
			dagql.Arg("engineVersion").Doc(`The engine version the module's source requires.`),
			dagql.Arg("gitHtmlRepoUrl").Doc(`The repository URL that source maps link into, for a git source.`),
			dagql.Arg("gitCommit").Doc(`The commit that source maps link into, for a git source.`),
		)
}

// namespacedDefinition selects mod's definition namespaced into mod.
func (s *moduleSourceSchema) namespacedDefinition(
	ctx context.Context,
	dag *dagql.Server,
	mod *core.Module,
) (inst dagql.ObjectResult[*core.Module], rerr error) {
	src := mod.Source.Value
	scopedSrc, err := core.ImplementationScopedModuleSource(ctx, src)
	if err != nil {
		return inst, fmt.Errorf("failed to scope module source for namespaced definition: %w", err)
	}
	schemaJSONFile, err := mod.Deps.SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get schema introspection json for namespaced definition: %w", err)
	}
	schemaJSONFileID, err := schemaJSONFile.ID()
	if err != nil {
		return inst, fmt.Errorf("failed to get schema introspection json ID for namespaced definition: %w", err)
	}
	defID, err := mod.Definition.Value.ID()
	if err != nil {
		return inst, fmt.Errorf("failed to get definition ID for namespaced definition: %w", err)
	}
	args := []dagql.NamedInput{
		{Name: "definition", Value: dagql.NewID[*core.Module](defID)},
		{Name: "introspectionJson", Value: dagql.NewID[*core.File](schemaJSONFileID)},
		{Name: "moduleName", Value: dagql.String(mod.NameField)},
		{Name: "engineVersion", Value: dagql.String(src.Self().EngineVersion)},
	}
	if git := src.Self().Git; src.Self().Kind == core.ModuleSourceKindGit && git != nil {
		args = append(args,
			dagql.NamedInput{Name: "gitHtmlRepoUrl", Value: dagql.String(git.HTMLRepoURL)},
			dagql.NamedInput{Name: "gitCommit", Value: dagql.String(git.Commit)},
		)
	}
	if err := dag.Select(ctx, scopedSrc, &inst, dagql.Selector{Field: "_moduleNamespacedDefinition", View: call.View(core.GeneratorProjectionVersion), Args: args}); err != nil {
		return inst, fmt.Errorf("failed to get namespaced definition for module %q: %w", mod.NameField, err)
	}
	return inst, nil
}

// moduleSourceNamespacedDefinition is the resolver of
// _moduleNamespacedDefinition: on a miss it loads the dependencies from the
// scoped source, as the definition fields do, and namespaces the definition
// into a module named by the arguments.
func (s *moduleSourceSchema) moduleSourceNamespacedDefinition(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args moduleNamespacedDefinitionArgs,
) (inst dagql.ObjectResult[*core.Module], rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	def, err := args.Definition.Load(ctx, dag)
	if err != nil {
		return inst, fmt.Errorf("failed to load definition for namespaced definition: %w", err)
	}
	// The receiver's engine version may be another client's; the core view
	// namespacing and validation see is the one this load requires.
	deps, entrypointDeps, err := s.loadDependencyModulesForEngineVersion(ctx, src, src, args.EngineVersion)
	if err != nil {
		return inst, fmt.Errorf("failed to load dependencies for namespaced definition: %w", err)
	}
	// The scoped source may be another client's with equal content, so
	// what else namespacing and validation read comes from the arguments.
	overrides := &core.SourceOverrides{EngineVersion: args.EngineVersion}
	if args.GitHTMLRepoURL != "" || args.GitCommit != "" {
		overrides.Git = &core.GitModuleSource{HTMLRepoURL: args.GitHTMLRepoURL, Commit: args.GitCommit}
	}
	mod := &core.Module{
		Source:          dagql.NonNull(src),
		ContextSource:   dagql.NonNull(src),
		NameField:       args.ModuleName,
		OriginalName:    src.Self().ModuleOriginalName,
		SDKConfig:       src.Self().SDK,
		Deps:            deps,
		EntrypointDeps:  entrypointDeps,
		SourceOverrides: overrides,
	}
	if mod.SDKConfig == nil {
		mod.SDKConfig = &core.SDKConfig{}
	}
	mod, err = withNamespacedDefinition(ctx, mod, def.Self(), args.ModuleName)
	if err != nil {
		return inst, err
	}
	namespaced := &core.Module{
		NameField:     mod.NameField,
		OriginalName:  mod.OriginalName,
		SDKConfig:     mod.SDKConfig.Clone(),
		Description:   def.Self().Description,
		ObjectDefs:    slices.Clone(mod.ObjectDefs),
		InterfaceDefs: slices.Clone(mod.InterfaceDefs),
		EnumDefs:      slices.Clone(mod.EnumDefs),
		Runtime:       def.Self().Runtime,
	}
	return dagql.NewObjectResultForCurrentCall(ctx, dag, namespaced)
}

// moduleDefinitionArgs are the identity of a cached module definition: the
// runtime container that reports it, the introspection schema that runtime
// was built with, and the module's name as loaded (LegacyNameOverride can
// change it after the source was scoped). Together with the receiver, the
// implementation-scoped source, they name the definition with no
// additional per-client input, so equivalent loads on different clients
// and engines share one result. The receiver's own digest still expands
// the source's user defaults, which can read the client's environment;
// that is an existing property of every SDK operation, not changed here.
type moduleDefinitionArgs struct {
	Runtime           core.ContainerID
	IntrospectionJSON core.FileID `name:"introspectionJson"`
	ModuleName        string
}

// moduleDefinitionField declares ModuleSource._moduleDefinition. The
// declaration is shared with tests so that what they check is the field's
// identity as installed: persistable, no per-client input, these arguments.
func moduleDefinitionField(resolver dagql.NodeFuncHandler[*core.ModuleSource, moduleDefinitionArgs, dagql.ObjectResult[*core.Module]]) dagql.Field[*core.ModuleSource] {
	return dagql.NodeFunc("_moduleDefinition", resolver).
		IsPersistable().
		Doc(`The module's type definitions as its container runtime reports them.`,
			`Keyed on the implementation-scoped source, the runtime container, the dependencies' introspection schema and the loaded module name, so equivalent loads on different clients and engines share one result.`).
		Args(
			dagql.Arg("runtime").Doc(`The module's runtime container.`),
			dagql.Arg("introspectionJson").Doc(`The introspection schema JSON file the runtime was built with.`),
			dagql.Arg("moduleName").Doc(`The module's name as loaded.`),
		)
}

// moduleSourceModuleDefinition is the resolver of _moduleDefinition: on a
// miss it runs the runtime once with an empty function name, as the
// uncached path does, and returns a fresh definition-only module whose
// recorded call is this one. The introspection file argument is identity
// only; the runtime container was built with it.
func (s *moduleSourceSchema) moduleSourceModuleDefinition(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args moduleDefinitionArgs,
) (inst dagql.ObjectResult[*core.Module], rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	runtime, err := args.Runtime.Load(ctx, dag)
	if err != nil {
		return inst, fmt.Errorf("failed to load module runtime for module definition: %w", err)
	}
	schema, err := args.IntrospectionJSON.Load(ctx, dag)
	if err != nil {
		return inst, fmt.Errorf("failed to load schema introspection json for module definition: %w", err)
	}
	mod, err := s.moduleDefinitionDiscovery(ctx, src, runtime, schema, args.ModuleName)
	if err != nil {
		return inst, err
	}
	initialized, err := s.moduleDefinitionFromRuntime(ctx, dag, mod)
	if err != nil {
		return inst, err
	}
	def := moduleDefinitionOnly(mod, initialized)
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, dag, def)
	if err != nil {
		return inst, fmt.Errorf("failed to create module definition result for module %q: %w", args.ModuleName, err)
	}
	runtimeRecipe, _ := runtime.RecipeDigest(ctx)
	schemaRecipe, _ := schema.RecipeDigest(ctx)
	scopedSourceDigest, _ := src.ContentPreferredDigest(ctx)
	slog.Info("module definition computed", "module", args.ModuleName, "objects", len(def.ObjectDefs), "interfaces", len(def.InterfaceDefs), "enums", len(def.EnumDefs), "runtimeRecipe", runtimeRecipe, "schemaRecipe", schemaRecipe, "scopedSourceDigest", scopedSourceDigest)
	return inst, nil
}

// moduleDefViaRuntime obtains the module definition through the module's
// runtime: it loads the runtime (setting mod.Runtime as a side effect), then
// obtains the definition. For a container runtime the definition is the
// cached _moduleDefinition result, keyed on the implementation-scoped
// source, the runtime and the dependencies' schema, so a second client or a
// cold engine that imported it does not run the runtime. Any other runtime
// runs the runtime here, uncached, as before.
func (s *moduleSourceSchema) moduleDefViaRuntime(
	ctx context.Context,
	dag *dagql.Server,
	mod *core.Module,
	runtimeImpl core.Runtime,
) (*core.Module, error) {
	src := mod.Source.Value

	runtime, err := runtimeImpl.Runtime(ctx, mod.SDKDeps(), src)
	if err != nil {
		return nil, fmt.Errorf("failed to get module runtime: %w", err)
	}
	ctr, isContainer := runtime.AsContainer()
	if !isContainer {
		return s.moduleDefinitionFromRuntime(ctx, dag, mod)
	}
	mod.Runtime = dagql.NonNull(ctr)

	scopedSrc, err := core.ImplementationScopedModuleSource(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("failed to scope module source for module definition: %w", err)
	}
	// The schema the runtime runs with: the entrypoint's, when it has
	// dependencies of its own.
	schemaJSONFile, err := mod.SDKDeps().SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get schema introspection json for module definition: %w", err)
	}
	ctrID, err := ctr.ID()
	if err != nil {
		return nil, fmt.Errorf("failed to get module runtime ID for module definition: %w", err)
	}
	schemaJSONFileID, err := schemaJSONFile.ID()
	if err != nil {
		return nil, fmt.Errorf("failed to get schema introspection json ID for module definition: %w", err)
	}
	var def dagql.ObjectResult[*core.Module]
	if err := dag.Select(ctx, scopedSrc, &def, dagql.Selector{
		Field: "_moduleDefinition",
		Args: []dagql.NamedInput{
			{Name: "runtime", Value: dagql.NewID[*core.Container](ctrID)},
			{Name: "introspectionJson", Value: dagql.NewID[*core.File](schemaJSONFileID)},
			{Name: "moduleName", Value: dagql.String(mod.NameField)},
		},
	}); err != nil {
		return nil, fmt.Errorf("failed to get module definition for module %q: %w", mod.NameField, err)
	}
	mod.Definition = dagql.NonNull(def)
	// One line per lookup naming the identity's inputs, so two engines'
	// logs say whether a miss came from the runtime, the schema file or
	// the source.
	// The scoped source's recorded content digest is the identity the
	// lookup used; it is read, not recomputed, so a debug-mode source's
	// fresh randomness cannot make the two lines disagree.
	runtimeRecipe, _ := ctr.RecipeDigest(ctx)
	schemaRecipe, _ := schemaJSONFile.RecipeDigest(ctx)
	scopedSourceDigest, _ := scopedSrc.ContentPreferredDigest(ctx)
	slog.Info("module definition lookup", "module", mod.NameField, "hit", def.HitCache(), "runtimeRecipe", runtimeRecipe, "schemaRecipe", schemaRecipe, "scopedSourceDigest", scopedSourceDigest)
	return def.Self(), nil
}

// moduleDefinitionIdentity names one definition by its inputs: the recipe
// digests of the runtime and of the introspection file, and the module
// name. Recipe digests are portable: an imported row keeps them, and a
// result referenced by a handle derives them from its stored call frame.
// Engine-local numbers would not do: a scope that carries them can reach
// an exported closure through CurrentModule, and on the importing engine
// the same numbers can name different results.
func moduleDefinitionIdentity(ctx context.Context, runtime dagql.ObjectResult[*core.Container], schema dagql.ObjectResult[*core.File], moduleName string) (digest.Digest, error) {
	runtimeDigest, err := runtime.RecipeDigest(ctx)
	if err != nil {
		return "", fmt.Errorf("module definition identity: runtime: %w", err)
	}
	schemaDigest, err := schema.RecipeDigest(ctx)
	if err != nil {
		return "", fmt.Errorf("module definition identity: introspection json: %w", err)
	}
	return hashutil.HashStrings("ModuleSource._moduleDefinition", runtimeDigest.String(), schemaDigest.String(), moduleName), nil
}

// moduleDefinitionDiscovery gives runtime discovery its definition identity.
// The SDK-operation and currentModule scopes both use AsModuleVariantDigest
// to keep definitions with different runtimes, schemas or names separate.
func (s *moduleSourceSchema) moduleDefinitionDiscovery(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	runtime dagql.ObjectResult[*core.Container],
	schema dagql.ObjectResult[*core.File],
	moduleName string,
) (*core.Module, error) {
	identity, err := moduleDefinitionIdentity(ctx, runtime, schema, moduleName)
	if err != nil {
		return nil, err
	}
	mod, err := s.moduleDefinitionDiscoveryModule(ctx, src, moduleName, identity)
	if err != nil {
		return nil, err
	}
	mod.Runtime = dagql.NonNull(runtime)
	return mod, nil
}

func (s *moduleSourceSchema) moduleDefinitionDiscoveryModule(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	moduleName string,
	identity digest.Digest,
) (*core.Module, error) {
	deps, entrypointDeps, err := s.loadDependencyModules(ctx, src, src)
	if err != nil {
		return nil, fmt.Errorf("failed to load dependencies for module definition: %w", err)
	}
	mod := &core.Module{
		Source:                dagql.NonNull(src),
		ContextSource:         dagql.NonNull(src),
		NameField:             moduleName,
		OriginalName:          src.Self().ModuleOriginalName,
		SDKConfig:             src.Self().SDK,
		Deps:                  deps,
		EntrypointDeps:        entrypointDeps,
		AsModuleVariantDigest: identity.String(),
	}
	if mod.SDKConfig == nil {
		mod.SDKConfig = &core.SDKConfig{}
	}
	return mod, nil
}

// moduleDefinitionOnly keeps the reported types without discovery's source,
// dependencies or operation scope, so the cached result can be persisted.
func moduleDefinitionOnly(mod, initialized *core.Module) *core.Module {
	return &core.Module{
		NameField:     mod.NameField,
		OriginalName:  mod.OriginalName,
		SDKConfig:     mod.SDKConfig.Clone(),
		Description:   initialized.Description,
		ObjectDefs:    slices.Clone(initialized.ObjectDefs),
		InterfaceDefs: slices.Clone(initialized.InterfaceDefs),
		EnumDefs:      slices.Clone(initialized.EnumDefs),
		Runtime:       mod.Runtime,
	}
}

// moduleDefinitionFromRuntime runs the module's runtime once with no object
// or function name, which tells the SDK to return the module's definition
// (in terms of objects, fields and functions). It is the uncached step:
// _moduleDefinition's resolver on a miss, and the whole path for a runtime
// that is not a container. The discovery module carries its identity in
// AsModuleVariantDigest, which the SDK-operation scope includes in its key.
func (s *moduleSourceSchema) moduleDefinitionFromRuntime(
	ctx context.Context,
	dag *dagql.Server,
	mod *core.Module,
) (_ *core.Module, rerr error) {
	modName := mod.NameField

	ctx, span := core.Tracer(ctx).Start(ctx, "asModule getModDef", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)

	scopedMod, err := sdk.ScopeModuleForSDKOperation(ctx, mod, "getModDef", dag)
	if err != nil {
		return nil, fmt.Errorf("failed to create scoped module for getModDef: %w", err)
	}
	returnType, err := core.SelectTypeDefWithServer(ctx, dag, dagql.Selector{
		Field: "withObject",
		Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String("Module")}},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create module definition return type for module %q: %w", modName, err)
	}

	getModDefFn, err := core.NewModFunction(
		ctx,
		scopedMod,
		nil,
		core.NewFunction("", returnType))
	if err != nil {
		return nil, fmt.Errorf("failed to create module definition function for module %q: %w", modName, err)
	}
	result, err := getModDefFn.Call(ctx, &core.CallOpts{
		SkipSelfSchema: true,
		Server:         dag,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to call module %q to get functions: %w", modName, err)
	}
	resultInst, ok := result.(dagql.ObjectResult[*core.Module])
	if !ok {
		return nil, fmt.Errorf("expected Module result, got %T", result)
	}
	return resultInst.Self(), nil
}

// moduleTypesDefinitionArgs are the identity of a cached definition from an
// SDK that implements ModuleTypes (Dang, module entrypoints, module-based
// SDKs): the dependencies' introspection schema and the module's name as
// loaded. There is no runtime container to key on; such an SDK reads the
// types from the source itself, so the receiver (the implementation-scoped
// source) and these arguments cover everything the SDK reads.
type moduleTypesDefinitionArgs struct {
	IntrospectionJSON core.FileID `name:"introspectionJson"`
	ModuleName        string
}

// moduleTypesDefinitionField declares ModuleSource._moduleTypesDefinition,
// the ModuleTypes counterpart of _moduleDefinition.
func moduleTypesDefinitionField(resolver dagql.NodeFuncHandler[*core.ModuleSource, moduleTypesDefinitionArgs, dagql.ObjectResult[*core.Module]]) dagql.Field[*core.ModuleSource] {
	return dagql.NodeFunc("_moduleTypesDefinition", resolver).
		IsPersistable().
		Doc(`The module's type definitions as its SDK's moduleTypes reports them.`,
			`Keyed on the implementation-scoped source, the dependencies' introspection schema and the loaded module name, so equivalent loads on different clients and engines share one result.`).
		Args(
			dagql.Arg("introspectionJson").Doc(`The introspection schema JSON file of the module's dependencies.`),
			dagql.Arg("moduleName").Doc(`The module's name as loaded.`),
		)
}

// moduleTypesDefinition obtains the definition of a module whose SDK
// implements ModuleTypes through the cached _moduleTypesDefinition field.
func (s *moduleSourceSchema) moduleTypesDefinition(
	ctx context.Context,
	dag *dagql.Server,
	mod *core.Module,
) (inst dagql.ObjectResult[*core.Module], rerr error) {
	scopedSrc, err := core.ImplementationScopedModuleSource(ctx, mod.Source.Value)
	if err != nil {
		return inst, fmt.Errorf("failed to scope module source for module types definition: %w", err)
	}
	// The schema the SDK reads the types with: the entrypoint's, when it has
	// dependencies of its own.
	schemaJSONFile, err := mod.SDKDeps().SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get schema introspection json for module types definition: %w", err)
	}
	schemaJSONFileID, err := schemaJSONFile.ID()
	if err != nil {
		return inst, fmt.Errorf("failed to get schema introspection json ID for module types definition: %w", err)
	}
	if err := dag.Select(ctx, scopedSrc, &inst, dagql.Selector{
		Field: "_moduleTypesDefinition",
		Args: []dagql.NamedInput{
			{Name: "introspectionJson", Value: dagql.NewID[*core.File](schemaJSONFileID)},
			{Name: "moduleName", Value: dagql.String(mod.NameField)},
		},
	}); err != nil {
		return inst, err
	}
	return inst, nil
}

// moduleSourceModuleTypesDefinition is the resolver of
// _moduleTypesDefinition: on a miss it calls the SDK's ModuleTypes, as the
// uncached path did, and returns a fresh definition-only module. It builds
// its discovery module and its result the same way as
// moduleSourceModuleDefinition, minus the runtime.
func (s *moduleSourceSchema) moduleSourceModuleTypesDefinition(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args moduleTypesDefinitionArgs,
) (inst dagql.ObjectResult[*core.Module], rerr error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	typeDefsImpl, ok := src.Self().SDKImpl.AsModuleTypes()
	if !ok {
		return inst, fmt.Errorf("module source sdk does not implement module types")
	}
	schema, err := args.IntrospectionJSON.Load(ctx, dag)
	if err != nil {
		return inst, fmt.Errorf("failed to load schema introspection json for module types definition: %w", err)
	}
	schemaDigest, err := schema.RecipeDigest(ctx)
	if err != nil {
		return inst, fmt.Errorf("module types definition identity: introspection json: %w", err)
	}
	identity := hashutil.HashStrings("ModuleSource._moduleTypesDefinition", schemaDigest.String(), args.ModuleName)
	mod, err := s.moduleDefinitionDiscoveryModule(ctx, src, args.ModuleName, identity)
	if err != nil {
		return inst, err
	}
	initialized, err := typeDefsImpl.ModuleTypes(ctx, mod.SDKDeps(), src, mod)
	if err != nil {
		return inst, err
	}
	def := moduleDefinitionOnly(mod, initialized.Self())
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, dag, def)
	if err != nil {
		return inst, fmt.Errorf("failed to create module types definition result for module %q: %w", args.ModuleName, err)
	}
	return inst, nil
}

func (s *moduleSourceSchema) moduleSourceIntrospectionSchemaJSON(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args struct{},
) (inst dagql.Result[*core.File], rerr error) {
	// The module's own schema: an entrypoint's own dependencies don't feed it.
	deps, _, err := s.loadDependencyModules(ctx, src, src)
	if err != nil {
		return inst, err
	}
	file, err := deps.SchemaIntrospectionJSONFileForModule(ctx)
	if err != nil {
		return inst, err
	}
	return file, nil
}

func (s *moduleSourceSchema) moduleSourceClientSchemaIntrospectionJSON(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args struct {
		ClientVersion string `default:""`
	},
) (inst dagql.Result[*core.File], rerr error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return inst, err
	}
	dag, err := query.Server.Server(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	clientVersion := args.ClientVersion
	switch clientVersion {
	case "":
		clientVersion = src.Self().EngineVersion
	case modules.EngineVersionLatest:
		clientVersion = engine.Version
	}
	return s.clientSchemaIntrospectionJSONFile(ctx, dag, src, clientVersion)
}

func (s *moduleSourceSchema) moduleSourceWithModuleDefaults(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		ModuleDefaultsJSON      string
		ModuleDefaultsSignature string
	},
) (*core.ModuleSource, error) {
	src = src.Clone()
	src.ModuleDefaultsJSON = args.ModuleDefaultsJSON
	src.ModuleDefaultsSignature = args.ModuleDefaultsSignature
	return src, nil
}

// clientSchemaIntrospectionJSONFile builds the client-facing introspection
// schema for srcInst: only the bound module is installed, as a normal
// namespaced module, so a generated client reaches its functions via
// `dag.<moduleName>` and never through a promoted Query root. The module's own
// dependencies are deliberately excluded -- a client is generated for a single
// module plus core, not for its whole dependency graph. Unlike the
// module-facing schema, it hides no core types. This is the schema client
// codegen consumes.
//
// Core is described at the view of clientVersion, the engine version of the
// client the schema is for, mapped and capped like a declared version
// (engine.ModuleAPIViewVersion). The module is loaded at the version it
// declares, so it's named by its own rules (core.ModuleSource.NamingView), as
// the engine serves it to that client.
func (s *moduleSourceSchema) clientSchemaIntrospectionJSONFile(
	ctx context.Context,
	dag *dagql.Server,
	srcInst dagql.ObjectResult[*core.ModuleSource],
	clientVersion string,
) (dagql.Result[*core.File], error) {
	var inst dagql.Result[*core.File]

	// Start from only the default (core) deps: the module's own dependencies
	// must not leak into the client schema.
	codegenDeps, err := s.defaultSchemaBuilderForEngineVersion(ctx, clientVersion)
	if err != nil {
		return inst, fmt.Errorf("failed to load default dependencies: %w", err)
	}

	// Install the bound module like any dependency: namespaced under its own
	// name, NOT as an entrypoint. Clients must never promote a module's
	// functions to the Query root -- they are always reached via dag.<name>.
	// Transforming the source into a module requires a runtime SDK.
	if srcInst.Self().SDK != nil {
		// We must make sure to first check SDK to avoid checking a nil pointer on `SDKImpl`.
		if _, ok := srcInst.Self().SDKImpl.AsRuntime(); ok {
			var asModuleArgs []dagql.NamedInput
			if src := srcInst.Self(); src.ModuleDefaultsJSON != "" {
				asModuleArgs = []dagql.NamedInput{
					{Name: "moduleDefaultsJson", Value: dagql.String(src.ModuleDefaultsJSON)},
					{Name: "moduleDefaultsSignature", Value: dagql.String(src.ModuleDefaultsSignature)},
				}
			}
			var mod dagql.ObjectResult[*core.Module]
			if err := dag.Select(ctx, srcInst, &mod, dagql.Selector{Field: "asModule", Args: asModuleArgs}); err != nil {
				return inst, fmt.Errorf("failed to transform module source into module: %w", err)
			}

			codegenDeps = codegenDeps.With(core.NewUserMod(mod), core.InstallOpts{})
		}
	}

	return codegenDeps.SchemaIntrospectionJSONFileForClient(ctx)
}

// createStubModule creates an empty module definition (no SDK, no blueprints)
func createStubModule(ctx context.Context, mod *core.Module, dag *dagql.Server) (*core.Module, error) {
	typeDef, err := core.SelectTypeDefWithServer(ctx, dag, dagql.Selector{
		Field: "withObject",
		Args:  []dagql.NamedInput{{Name: "name", Value: dagql.String(mod.OriginalName)}},
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create stub typedef for no-sdk module %q: %w", mod.NameField, err)
	}

	mod, err = mod.WithObject(ctx, typeDef)
	if err != nil {
		return nil, fmt.Errorf("failed to get module definition for no-sdk module %q: %w", mod.NameField, err)
	}

	return mod, nil
}
func (s *moduleSourceSchema) moduleSourceImplementationScoped(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args struct{},
) (inst dagql.ObjectResult[*core.ModuleSource], err error) {
	sourceDigest, err := src.Self().SourceImplementationDigest(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get module source implementation digest: %w", err)
	}
	scopedDigestInputs := []string{"ModuleSource._implementationScoped", sourceDigest.String()}
	// See moduleImplementationScoped.
	if origin := src.Self().OriginSymbolic(); origin != "" {
		scopedDigestInputs = append(scopedDigestInputs, "originSymbolic:"+origin)
	}
	scopedDigest := hashutil.HashStrings(scopedDigestInputs...)
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}
	inst, err = dagql.NewObjectResultForCurrentCall(ctx, dag, src.Self().Clone())
	if err != nil {
		return inst, err
	}
	return inst.WithContentDigest(ctx, scopedDigest)
}

// resolveDefaultPathContextSource selects the context for legacy default paths
// and its module cache variant. Value contexts take precedence over refs.
func resolveDefaultPathContextSource(
	ctx context.Context,
	dag *dagql.Server,
	src dagql.ObjectResult[*core.ModuleSource],
	contextSource dagql.Optional[core.ModuleSourceID],
	contextRef, contextPin string,
) (dagql.ObjectResult[*core.ModuleSource], string, error) {
	var err error
	defaultPathContextSrc := src
	switch {
	case contextSource.Valid:
		defaultPathContextSrc, err = contextSource.Value.Load(ctx, dag)
		if err != nil {
			return defaultPathContextSrc, "", fmt.Errorf("failed to load defaultPath context source: %w", err)
		}
	case contextRef != "":
		contextSourceArgs := []dagql.NamedInput{
			{Name: "refString", Value: dagql.String(contextRef)},
			// The context source is used only as a +defaultPath context
			// directory, never served as a module, so tolerate a ref with no
			// dagger config file. A migrated workspace root is a Workspace
			// (dagger.toml), not a Module (dagger.json); without this, a remote
			// (git) workspace fails to resolve legacy-default-path modules while
			// a local one succeeds (local module sources already tolerate this).
			{Name: "allowNotExists", Value: dagql.Boolean(true)},
		}
		if contextPin != "" {
			contextSourceArgs = append(contextSourceArgs, dagql.NamedInput{
				Name: "refPin", Value: dagql.String(contextPin),
			})
		}
		err = dag.Select(ctx, dag.Root(), &defaultPathContextSrc, dagql.Selector{
			Field: "moduleSource",
			Args:  contextSourceArgs,
		})
		if err != nil {
			return defaultPathContextSrc, "", fmt.Errorf("failed to load defaultPath context source: %w", err)
		}
	}
	defaultPathContextSourceVariant := ""
	switch {
	case contextSource.Valid && defaultPathContextSrc.Self().Workspace.Self() != nil:
		// A source loaded through a workspace is named by its ref string
		// without the commit, as a ref passed in contextRef is: the files it
		// supplies reach a function through its arguments, so a new commit
		// doesn't make the module a different variant.
		defaultPathContextSourceVariant = hashutil.HashStrings(
			"defaultPathContextSource",
			defaultPathContextSrc.Self().AsString(),
		).String()
	case contextSource.Valid:
		// A source passed by ID may not carry a recipe digest (handle-form
		// IDs), and a Dir source has no ref string, so key the variant on the
		// context tree's content instead.
		if contextDir := defaultPathContextSrc.Self().ContextDirectory; contextDir.Self() != nil {
			var contextDirDigest string
			if err := dag.Select(ctx, contextDir, &contextDirDigest, dagql.Selector{Field: "digest"}); err != nil {
				return defaultPathContextSrc, "", fmt.Errorf("defaultPath context source digest: %w", err)
			}
			defaultPathContextSourceVariant = hashutil.HashStrings(
				"defaultPathContextSource",
				contextDirDigest,
			).String()
		} else {
			defaultPathContextSourceVariant = hashutil.HashStrings(
				"defaultPathContextSource",
				defaultPathContextSrc.Self().AsString(),
				defaultPathContextSrc.Self().Pin(),
			).String()
		}
	case contextRef != "":
		defaultPathContextSourceVariant = hashutil.HashStrings(
			contextRef,
			contextPin,
		).String()
	}
	return defaultPathContextSrc, defaultPathContextSourceVariant, nil
}

// moduleSourceAsModuleArgs are ModuleSource.asModule's arguments.
type moduleSourceAsModuleArgs struct {
	// This internal-only flag allows us to force SDK modules to enable default function
	// caching even when they are on older modules, which ensures they don't see a regression
	// right after function caching is enabled. It can be removed after SDKs have been updated
	// to latest engine versions.
	ForceDefaultFunctionCaching bool `internal:"true" default:"false"`

	// LegacyDefaultPath marks modules projected from legacy workspace fields.
	// The caller should also pass DefaultPathContextSourceRef so
	// +defaultPath inputs resolve from the legacy project/workspace context.
	LegacyDefaultPath bool `internal:"true" default:"false"`

	// LegacyArgCustomizationsJSON is a JSON-encoded []*modules.ModuleConfigArgument
	// carrying arg customizations from the workspace dagger.json.
	// Applied after type defs are populated so constructor arg metadata
	// (Ignore, DefaultPath, etc.) can be overridden before Install.
	LegacyArgCustomizationsJSON string `internal:"true" default:""`

	// LegacyNameOverride, when non-empty, overrides the module name.
	LegacyNameOverride string `internal:"true" default:""`

	// LegacyWorkspaceConfigJSON is a JSON-encoded map[string]any
	// carrying workspace config defaults from the workspace dagger.json.
	LegacyWorkspaceConfigJSON string `internal:"true" default:""`

	// LegacyDefaultsFromDotEnv, when true and workspace config is set,
	// also load .env defaults for args not found in WorkspaceConfig.
	LegacyDefaultsFromDotEnv bool `internal:"true" default:"false"`

	// ModuleDefaultsJSON is a JSON-encoded workspace.ModuleDefaults: what the
	// dagger.toml entry that installs the module gives it.
	ModuleDefaultsJSON string `internal:"true" default:""`

	// ModuleDefaultsSignature signs ModuleDefaultsJSON for the receiver's code
	// with the engine's secret salt: the defaults read the main client's
	// secrets and files, so defaults that a client forges, or takes from
	// another module's load, must not load.
	ModuleDefaultsSignature string `internal:"true" default:""`

	// DefaultPathContextSourceRef, when set, loads implementation code from
	// the receiver but resolves +defaultPath inputs from this source ref.
	DefaultPathContextSourceRef string `internal:"true" default:""`

	// DefaultPathContextSourcePin pins DefaultPathContextSourceRef when set.
	DefaultPathContextSourcePin string `internal:"true" default:""`

	// DefaultPathContextSource supplies an already-resolved source whose
	// tree +defaultPath inputs resolve from, taking precedence over
	// DefaultPathContextSourceRef. Value workspaces pass their own
	// (possibly overlaid) root tree this way: no ref string names it, and
	// a frozen workspace's commits may exist nowhere a ref could fetch
	// from.
	DefaultPathContextSource dagql.Optional[core.ModuleSourceID] `internal:"true"`
}

func (s *moduleSourceSchema) moduleSourceAsModule(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	args moduleSourceAsModuleArgs,
) (inst dagql.ObjectResult[*core.Module], err error) {
	// The loaded module is keyed by its source and these arguments, and
	// stands for what loading it read. A call it makes that is keyed per
	// call, session or client, such as resolving a default-path context
	// named by ref from the caller, reads what another session may see
	// otherwise: then the module stays in this session, and no longer than
	// what it read.
	resolverCtx := ctx
	ctx, scopes := dagql.WithCallScopes(ctx)
	// Deferred before the runtime prebuild's join below, so it runs after
	// it and sees every call the prebuild made.
	defer func() { keepWithWhatItRead(resolverCtx, scopes, "module "+src.Self().ModuleName, err) }()

	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return inst, fmt.Errorf("failed to get dag server: %w", err)
	}

	if src.Self().ModuleName == "" {
		return inst, fmt.Errorf("module name must be set")
	}

	// Legacy workspace-only fields are ignored by generic module loading.
	// User-facing loaders that cannot honor them enforce policy before calling asModule.
	// Check engine version compatibility
	engineVersion := src.Self().EngineVersion
	if !engine.CheckVersionCompatibility(engineVersion, engine.MinimumModuleVersion) {
		return inst, fmt.Errorf("module requires dagger %s, but support for that version has been removed", engineVersion)
	}
	if !engine.CheckMaxVersionCompatibility(engineVersion, engine.BaseVersion(engine.Version)) {
		return inst, fmt.Errorf("module requires dagger %s, but you have %s", engineVersion, engine.Version)
	}

	originalSrc := src
	execSrc := src
	defaultPathContextSrc, defaultPathContextSourceVariant, err := resolveDefaultPathContextSource(
		ctx, dag, src, args.DefaultPathContextSource,
		args.DefaultPathContextSourceRef, args.DefaultPathContextSourcePin,
	)
	if err != nil {
		return inst, err
	}
	if src.Self().Blueprint.Self() != nil {
		execSrc = src.Self().Blueprint
		if len(originalSrc.Self().Toolchains) > 0 {
			var sourceIDs []core.ModuleSourceID
			for _, toolchainSrc := range originalSrc.Self().Toolchains {
				srcID, err := toolchainSrc.ID()
				if err != nil {
					return inst, fmt.Errorf("failed to get toolchain source ID for blueprint: %w", err)
				}
				sourceIDs = append(sourceIDs, dagql.NewID[*core.ModuleSource](srcID))
			}
			if err := dag.Select(ctx, execSrc, &execSrc, dagql.Selector{
				Field: "withToolchains",
				Args: []dagql.NamedInput{
					{
						Name:  "toolchains",
						Value: dagql.ArrayInput[core.ModuleSourceID](sourceIDs),
					},
				},
			}); err != nil {
				return inst, fmt.Errorf("unable to set toolchains with blueprint: %w", err)
			}
		}
	}

	mod := &core.Module{
		Source:                        dagql.NonNull(execSrc),
		ContextSource:                 dagql.NonNull(defaultPathContextSrc),
		NameField:                     originalSrc.Self().ModuleName,
		OriginalName:                  execSrc.Self().ModuleOriginalName,
		SDKConfig:                     execSrc.Self().SDK,
		DisableDefaultFunctionCaching: execSrc.Self().DisableDefaultFunctionCaching,
	}
	if mod.SDKConfig == nil {
		mod.SDKConfig = &core.SDKConfig{}
	}

	// A runtime that doesn't need the module's dependencies builds while
	// they load. A load that finds its definition cached doesn't need the
	// build, so the build stops when the load returns.
	prebuildCtx, cancelPrebuild := context.WithCancel(ctx)
	var prebuildErr error
	prebuildDone := make(chan struct{})
	go func() {
		defer close(prebuildDone)
		prebuildErr = prebuildModuleRuntime(prebuildCtx, execSrc)
	}()
	// Namespacing the module's definition reads the core API's typedefs as
	// the module's engine version sees them, which an engine builds once per
	// version. They don't depend on the module's dependencies either.
	coreTypeDefsDone := make(chan struct{})
	go func() {
		defer close(coreTypeDefsDone)
		s.loadCoreTypeDefs(prebuildCtx, execSrc.Self().EngineVersion)
	}()
	defer func() {
		cancelPrebuild()
		<-prebuildDone
		<-coreTypeDefsDone
	}()
	mod.Deps, mod.EntrypointDeps, err = s.loadDependencyModules(ctx, execSrc, defaultPathContextSrc)
	if err != nil {
		return inst, fmt.Errorf("failed to load dependencies as modules: %w", err)
	}
	select {
	case <-prebuildDone:
		if prebuildErr != nil {
			return inst, fmt.Errorf("failed to build module runtime: %w", prebuildErr)
		}
	default:
		// Still building: the definition below waits for the same build,
		// unless it is cached.
	}

	// apply ForceDefaultFunctionCaching if requested
	if args.ForceDefaultFunctionCaching {
		mod.DisableDefaultFunctionCaching = false
	}
	// Keep the per-session content cache distinct for module variants produced
	// from the same source with different internal asModule options.
	mod.AsModuleVariantDigest = withModuleDefaultsVariant(hashutil.HashStrings(
		"asModuleVariant",
		defaultPathContextSourceVariant,
		fmt.Sprintf("%t", args.ForceDefaultFunctionCaching),
		args.LegacyNameOverride,
		fmt.Sprintf("%t", args.LegacyDefaultPath),
		args.LegacyWorkspaceConfigJSON,
		fmt.Sprintf("%t", args.LegacyDefaultsFromDotEnv),
		args.LegacyArgCustomizationsJSON,
	).String(), args.ModuleDefaultsJSON)

	// Apply legacy settings that must be set before Install runs.
	if args.LegacyNameOverride != "" {
		mod.NameField = args.LegacyNameOverride
	}
	if args.LegacyDefaultPath {
		mod.LegacyDefaultPath = true
	}
	if args.LegacyWorkspaceConfigJSON != "" {
		var wsConfig map[string]any
		if err := json.Unmarshal([]byte(args.LegacyWorkspaceConfigJSON), &wsConfig); err != nil {
			return inst, fmt.Errorf("decoding legacy workspace config: %w", err)
		}
		mod.WorkspaceConfig = wsConfig
		mod.DefaultsFromDotEnv = args.LegacyDefaultsFromDotEnv
	}

	// Initialize module based on SDK presence
	if execSrc.Self().SDKImpl != nil {
		mod, err = s.runModuleDefInSDK(ctx, mod)
		if err != nil {
			return inst, err
		}
	} else {
		// No SDK - create stub module
		mod, err = createStubModule(ctx, mod, dag)
		if err != nil {
			return inst, err
		}
	}

	if err := applyModuleDefaults(ctx, dag, src, mod, args.ModuleDefaultsJSON, args.ModuleDefaultsSignature); err != nil {
		return inst, err
	}

	// Apply legacy arg customizations and workspace defaults after type defs
	// are populated (SDK codegen has run) but before the result is cached.
	if args.LegacyWorkspaceConfigJSON != "" {
		if err := mod.ApplyWorkspaceDefaultsToTypeDefs(ctx, dag); err != nil {
			return inst, err
		}
	}
	if args.LegacyArgCustomizationsJSON != "" {
		var customizations []*modules.ModuleConfigArgument
		if err := json.Unmarshal([]byte(args.LegacyArgCustomizationsJSON), &customizations); err != nil {
			return inst, fmt.Errorf("decoding legacy arg customizations: %w", err)
		}
		mod.LegacyArgCustomizations = customizations
		if err := mod.ApplyLegacyCustomizationsToTypeDefs(ctx, dag, customizations); err != nil {
			return inst, err
		}
	}

	inst, err = dagql.NewObjectResultForCurrentCall(ctx, dag, mod)
	if err != nil {
		return inst, fmt.Errorf("failed to create instance for module %q: %w", src.Self().ModuleName, err)
	}
	return inst, nil
}

// moduleSourceAsModuleCacheKey keeps a module loaded from a source with a
// content identity past its session, as the module's definitions are kept: a
// later session, or an engine the module is sent to, then loads the same
// source without loading it again. A source without one is its client's
// alone, and so is the module loaded from it.
func (s *moduleSourceSchema) moduleSourceAsModuleCacheKey(ctx context.Context, src dagql.ObjectResult[*core.ModuleSource], _ moduleSourceAsModuleArgs, req *dagql.CallRequest) error {
	frame, err := src.ResultCall()
	if err != nil {
		return fmt.Errorf("module source call: %w", err)
	}
	if frame.ContentDigest() != "" {
		req.IsPersistable = true
	}
	return nil
}

// eagerRuntimeInput keys a module's load by whether its client asked for
// the module's runtime to be built as it loads (EagerRuntime), which
// runModuleDefInSDK reads from the client: a lazy load hasn't built it, so it
// isn't one an eager client can take.
var eagerRuntimeInput = dagql.ImplicitInput{
	Name: "eagerRuntime",
	Resolver: func(ctx context.Context, _ map[string]dagql.Input) (dagql.Input, error) {
		md, err := engine.ClientMetadataFromContext(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get client metadata: %w", err)
		}
		return dagql.NewBoolean(md.EagerRuntime), nil
	},
}

// keepWithWhatItRead keeps the result of the resolver running under
// resolverCtx no wider and no longer than the calls scopes recorded: in its
// session when one of them was keyed per call, session or client, not past
// their earliest expiry, and not reused at all when one of them declined
// reuse (dagql.DeclineReuse). what names the result in the debug log. When
// the resolver failed (err) it only declines reuse, as the call that catches
// its error must know that it stands for a call that declined it.
func keepWithWhatItRead(resolverCtx context.Context, scopes *dagql.CallScopes, what string, err error) {
	if scopes.ReuseDeclined() {
		// What is read from a result that declined reuse isn't reused either.
		dagql.DeclineReuse(resolverCtx)
	}
	if err != nil {
		return
	}
	if bound := scopes.SessionBound(); bound != "" {
		slog.Debug("result bound to its session", "result", what, "boundBy", bound)
		dagql.BindToSession(resolverCtx)
	}
	dagql.ExpireBy(resolverCtx, scopes.ExpiresAtUnix())
}

// runtimePrebuilds bounds the engine's runtime prebuilds in flight to one per
// CPU the engine runs on, and at least 4. Builds that run together share
// what they compile in common, so more at once finish sooner where there are
// CPUs to run them; past that, each one only adds CPU and memory.
var runtimePrebuilds = semaphore.NewWeighted(int64(maxRuntimePrebuilds))

// maxRuntimePrebuilds is the engine's GOMAXPROCS, at least 4: the CPUs the
// engine may run on, or GOMAXPROCS when it's set. A CPU quota on the engine's
// container doesn't count, since the engine runs in a child cgroup of it,
// which Go doesn't read the quota of.
var maxRuntimePrebuilds = max(4, runtime.GOMAXPROCS(0))

// prebuildModuleRuntime builds src's runtime when its SDK can build it
// without the module's dependencies (core.RuntimePrebuilder).
func prebuildModuleRuntime(ctx context.Context, src dagql.ObjectResult[*core.ModuleSource]) error {
	if src.Self().SDKImpl == nil {
		return nil
	}
	runtimeImpl, ok := src.Self().SDKImpl.AsRuntime()
	if !ok {
		return nil
	}
	prebuilder, ok := runtimeImpl.(core.RuntimePrebuilder)
	if !ok {
		return nil
	}
	if err := runtimePrebuilds.Acquire(ctx, 1); err != nil {
		return err
	}
	defer runtimePrebuilds.Release(1)
	return prebuilder.PrebuildRuntime(ctx, src)
}

// load the given module source's dependencies as modules
// BuildLegacyAsModuleArgs is the single builder for the asModule args salted
// into AsModuleVariantDigest, so every load path yields one module identity.
func BuildLegacyAsModuleArgs(
	nameOverride string,
	legacyDefaultPath bool,
	defaultPathContextSourceRef string,
	defaultPathContextSourcePin string,
	configDefaults map[string]any,
	defaultsFromDotEnv bool,
	argCustomizations []*modules.ModuleConfigArgument,
) ([]dagql.NamedInput, error) {
	args := []dagql.NamedInput{}
	if nameOverride != "" {
		args = append(args, dagql.NamedInput{
			Name: "legacyNameOverride", Value: dagql.String(nameOverride),
		})
	}
	if legacyDefaultPath {
		args = append(args, dagql.NamedInput{
			Name: "legacyDefaultPath", Value: dagql.Boolean(true),
		})
	}
	if defaultPathContextSourceRef != "" {
		args = append(args, dagql.NamedInput{
			Name: "defaultPathContextSourceRef", Value: dagql.String(defaultPathContextSourceRef),
		})
		if defaultPathContextSourcePin != "" {
			args = append(args, dagql.NamedInput{
				Name: "defaultPathContextSourcePin", Value: dagql.String(defaultPathContextSourcePin),
			})
		}
	}
	if len(configDefaults) > 0 {
		wsJSON, err := json.Marshal(configDefaults)
		if err != nil {
			return nil, fmt.Errorf("encoding workspace config: %w", err)
		}
		args = append(args, dagql.NamedInput{
			Name: "legacyWorkspaceConfigJson", Value: dagql.String(string(wsJSON)),
		})
		if defaultsFromDotEnv {
			args = append(args, dagql.NamedInput{
				Name: "legacyDefaultsFromDotEnv", Value: dagql.Boolean(true),
			})
		}
	}
	if len(argCustomizations) > 0 {
		custJSON, err := json.Marshal(argCustomizations)
		if err != nil {
			return nil, fmt.Errorf("encoding arg customizations: %w", err)
		}
		args = append(args, dagql.NamedInput{
			Name: "legacyArgCustomizationsJson", Value: dagql.String(string(custJSON)),
		})
	}
	return args, nil
}

// ModuleDefaultsAsModuleArgs returns the asModule args that give src's module
// the defaults of the dagger.toml entry that installs it, if it has any.
func ModuleDefaultsAsModuleArgs(ctx context.Context, salt []byte, src dagql.ObjectResult[*core.ModuleSource], defaults workspace.ModuleDefaults) ([]dagql.NamedInput, error) {
	if len(defaults.SchemaOverlay) == 0 && len(defaults.Settings) == 0 {
		return nil, nil
	}
	encoded, err := json.Marshal(defaults)
	if err != nil {
		return nil, fmt.Errorf("encoding module defaults: %w", err)
	}
	binding, err := moduleDefaultsBinding(ctx, src)
	if err != nil {
		return nil, err
	}
	return []dagql.NamedInput{
		{Name: "moduleDefaultsJson", Value: dagql.String(encoded)},
		{Name: "moduleDefaultsSignature", Value: dagql.String(moduleDefaultsSignature(salt, binding, string(encoded)))},
	}, nil
}

// withModuleDefaultsVariant salts a module variant's digest with its module
// defaults, if it has any, so that a module without them keeps its digest.
func withModuleDefaultsVariant(variant, encoded string) string {
	if encoded == "" {
		return variant
	}
	return hashutil.HashStrings(variant, encoded).String()
}

// moduleDefaultsBinding names the code of src, which the module defaults
// signed for it apply to.
func moduleDefaultsBinding(ctx context.Context, src dagql.ObjectResult[*core.ModuleSource]) (string, error) {
	dgst, err := src.Self().ContextDirectory.ContentPreferredDigest(ctx)
	if err != nil {
		return "", fmt.Errorf("module defaults: module source context: %w", err)
	}
	return dgst.String() + "\x00" + src.Self().SourceRootSubpath, nil
}

func moduleDefaultsSignature(salt []byte, binding, encoded string) string {
	mac := hmac.New(sha256.New, salt)
	mac.Write([]byte(binding + "\x00" + encoded))
	return hex.EncodeToString(mac.Sum(nil))
}

// decodeModuleDefaults returns the module defaults that encoded holds, if
// signature signs them for the code that binding names.
func decodeModuleDefaults(salt []byte, binding, encoded, signature string) (workspace.ModuleDefaults, error) {
	var defaults workspace.ModuleDefaults
	if !hmac.Equal([]byte(signature), []byte(moduleDefaultsSignature(salt, binding, encoded))) {
		return defaults, errors.New("module defaults: invalid signature")
	}
	dec := json.NewDecoder(strings.NewReader(encoded))
	dec.UseNumber()
	if err := dec.Decode(&defaults); err != nil {
		return defaults, fmt.Errorf("decoding module defaults: %w", err)
	}
	return defaults, nil
}

// applyModuleDefaults gives mod the defaults that ModuleDefaultsAsModuleArgs
// signed for src.
func applyModuleDefaults(ctx context.Context, dag *dagql.Server, src dagql.ObjectResult[*core.ModuleSource], mod *core.Module, encoded, signature string) error {
	if encoded == "" {
		return nil
	}
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return err
	}
	binding, err := moduleDefaultsBinding(ctx, src)
	if err != nil {
		return err
	}
	defaults, err := decodeModuleDefaults(query.SecretSalt(), binding, encoded, signature)
	if err != nil {
		return err
	}
	if err := mod.ApplySchemaOverlay(ctx, dag, defaults.SchemaOverlay, defaults.Client); err != nil {
		return err
	}
	if len(defaults.Settings) == 0 {
		return nil
	}
	mod.WorkspaceConfig = defaults.Settings
	mod.ClientSettingNames = slices.Sorted(maps.Keys(defaults.Settings))
	return mod.ApplyClientSettingNames(ctx, dag)
}

// loadDependencyModules loads src's dependencies as modules, into the
// schema they feed: the module's own (moduleDeps), or, when src lists them
// as its entrypoint's own (ModuleSource.EntrypointOnlyDependencies), the
// entrypoint's (entrypointDeps), leaving the module's own schema the core's
// alone. entrypointDeps is nil when the entrypoint has none of its own.
func (s *moduleSourceSchema) loadDependencyModules(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	defaultPathContextSrc dagql.ObjectResult[*core.ModuleSource],
) (moduleDeps, entrypointDeps *core.SchemaBuilder, _ error) {
	return s.loadDependencyModulesForEngineVersion(ctx, src, defaultPathContextSrc, src.Self().EngineVersion)
}

// loadDependencyModulesForEngineVersion is loadDependencyModules with the
// core module's view pinned to engineVersion instead of src's.
func (s *moduleSourceSchema) loadDependencyModulesForEngineVersion(
	ctx context.Context,
	src dagql.ObjectResult[*core.ModuleSource],
	defaultPathContextSrc dagql.ObjectResult[*core.ModuleSource],
	engineVersion string,
) (moduleDeps, entrypointDeps *core.SchemaBuilder, rerr error) {
	ctx, span := core.Tracer(ctx).Start(ctx, "load dep modules", telemetry.Internal())
	defer telemetry.EndWithCause(span, &rerr)

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, nil, err
	}
	dag, err := query.Server.Server(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	var eg errgroup.Group
	depMods := make([]dagql.ObjectResult[*core.Module], len(src.Self().Dependencies))
	for i, depSrc := range src.Self().Dependencies {
		eg.Go(func() error {
			return dag.Select(ctx, depSrc, &depMods[i],
				dagql.Selector{Field: "asModule"},
			)
		})
	}
	tcMods := make([]dagql.ObjectResult[*core.Module], len(src.Self().Toolchains))
	for i, tcSrc := range src.Self().Toolchains {
		eg.Go(func() error {
			// Must match pendingRelatedModule (session_workspaces.go).
			var cfg *modules.ModuleConfigDependency
			if i < len(src.Self().ConfigToolchains) {
				cfg = src.Self().ConfigToolchains[i]
			}
			var (
				nameOverride      string
				configDefaults    map[string]any
				argCustomizations []*modules.ModuleConfigArgument
			)
			if cfg != nil {
				nameOverride = cfg.Name
				configDefaults = workspace.ExtractConfigDefaults(cfg.Customizations)
				argCustomizations = cfg.Customizations
			}
			var dpRef, dpPin string
			if defaultPathContextSrc.Self() != nil {
				if defaultPathContextSrc.Self().Kind == core.ModuleSourceKindLocal {
					if _, err := defaultPathContextSrc.Self().LocalContextDirectoryPath(); err != nil {
						return err
					}
				}
				dpRef = defaultPathContextSrc.Self().AsString()
				dpPin = defaultPathContextSrc.Self().Pin()
			}
			toolchainAsModuleArgs, err := BuildLegacyAsModuleArgs(
				nameOverride,
				false, // related modules never set LegacyDefaultPath (see pendingRelatedModule)
				dpRef,
				dpPin,
				configDefaults,
				false, // DefaultsFromDotEnv is not set for related modules
				argCustomizations,
			)
			if err != nil {
				return fmt.Errorf("build toolchain asModule args: %w", err)
			}
			return dag.Select(ctx, tcSrc, &tcMods[i],
				dagql.Selector{Field: "asModule", Args: toolchainAsModuleArgs},
			)
		})
	}

	if err := eg.Wait(); err != nil {
		return nil, nil, fmt.Errorf("failed to load module dependencies: %w", err)
	}

	base, err := s.defaultSchemaBuilderForEngineVersion(ctx, engineVersion)
	if err != nil {
		return nil, nil, err
	}
	mods := make([]core.Mod, len(depMods))
	for i, depMod := range depMods {
		mods[i] = core.NewUserMod(depMod)
	}
	deps := base.Append(mods...)
	if src.Self().EntrypointOnlyDependencies && len(mods) > 0 {
		return base, deps, nil
	}
	return deps, nil, nil
}

// defaultSchemaBuilderForEngineVersion returns a SchemaBuilder seeded with
// only the default (core) dependencies, with the core module pinned to the
// view of engineVersion, capped at the engine's (engine.ModuleAPIViewVersion).
// Callers append the user modules they want to expose; each is named by the
// rules of the version it declares (see core.ModuleSource.NamingView), not by
// engineVersion.
func (s *moduleSourceSchema) defaultSchemaBuilderForEngineVersion(
	ctx context.Context,
	engineVersion string,
) (*core.SchemaBuilder, error) {
	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, err
	}
	defaultDeps, err := query.DefaultDeps(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get default dependencies: %w", err)
	}
	baseMods := defaultDeps.Mods()
	for i, depMod := range baseMods {
		if coreMod, ok := depMod.(*CoreMod); ok {
			baseMods[i] = coreMod.WithView(call.View(engine.ModuleAPIViewVersion(engineVersion)))
		}
	}
	return core.NewSchemaBuilder(query, baseMods), nil
}

// loadCoreTypeDefs builds the core API's typedefs as engineVersion sees
// them, unless the engine already has. A failure is left for the load that
// needs them to report: they aren't kept, so that load builds them again.
func (s *moduleSourceSchema) loadCoreTypeDefs(ctx context.Context, engineVersion string) {
	deps, err := s.defaultSchemaBuilderForEngineVersion(ctx, engineVersion)
	if err != nil {
		return
	}
	for _, mod := range deps.Mods() {
		if coreMod, ok := mod.(*CoreMod); ok {
			_, _ = coreMod.TypeDefs(ctx, nil)
		}
	}
}

func (s *moduleSourceSchema) moduleSourceWithClient(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Generator dagql.String
		OutputDir dagql.String
	},
) (*core.ModuleSource, error) {
	src = src.EditedClone()

	if src.ConfigClients == nil {
		src.ConfigClients = []*modules.ModuleConfigClient{}
	}

	moduleConfigClient := &modules.ModuleConfigClient{
		Generator: args.Generator.String(),
		Directory: args.OutputDir.String(),
	}

	for _, client := range src.ConfigClients {
		if filepath.Clean(client.Directory) == filepath.Clean(moduleConfigClient.Directory) {
			return nil, fmt.Errorf("a client is already generated in the %s directory", client.Directory)
		}
	}

	// Verify that the generator can be loaded as a module and clean
	// the generator path if it's a local path.
	if !sdk.IsModuleSDKBuiltin(moduleConfigClient.Generator) {
		dag, err := core.CurrentDagqlServer(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get dag server: %w", err)
		}

		query, err := core.CurrentQuery(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get current query: %w", err)
		}

		bk, err := query.Engine(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to get engine client: %w", err)
		}

		clientModule, err := core.ResolveDepToSource(ctx, bk, dag, src, moduleConfigClient.Generator, "", "")
		if err != nil {
			return nil, fmt.Errorf("failed to resolve client module source: %w", err)
		}

		if clientModule.Self().Kind == core.ModuleSourceKindLocal {
			moduleConfigClient.Generator = filepath.Clean(moduleConfigClient.Generator)
		}
	}

	src.ConfigClients = append(src.ConfigClients, moduleConfigClient)

	return src, nil
}

func (s *moduleSourceSchema) moduleSourceWithUpdatedClients(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Clients []string
	},
) (*core.ModuleSource, error) {
	dag, err := core.CurrentDagqlServer(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get dag server: %w", err)
	}

	query, err := core.CurrentQuery(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get current query: %w", err)
	}

	bk, err := query.Engine(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get engine client: %w", err)
	}

	updateReqs := make(map[string]string, len(args.Clients))
	for _, updateArg := range args.Clients {
		source, version, _ := strings.Cut(updateArg, "@")
		updateReqs[source] = version
	}

	src = src.EditedClone()
	newClientConfig := make([]*modules.ModuleConfigClient, len(src.ConfigClients))
	for i, client := range src.ConfigClients {
		clientGeneratorSource, _, _ := strings.Cut(client.Generator, "@")

		// If the client is a builtin SDK, the version is tied to the engine so we skip it.
		if sdk.IsModuleSDKBuiltin(client.Generator) {
			newClientConfig[i] = client.Clone()
			continue
		}

		// If there is an update request but the client is not in the input list, skip it
		if _, ok := updateReqs[clientGeneratorSource]; !ok && len(updateReqs) > 0 {
			newClientConfig[i] = client.Clone()
			continue
		}

		// At that point, we know that the client must be updated either with a given version
		// or for a global update.
		var clientModule dagql.ObjectResult[*core.ModuleSource]
		clientModule, err = core.ResolveDepToSource(ctx, bk, dag, src, client.Generator, "", "")
		if err != nil {
			return nil, fmt.Errorf("failed to resolve client module source: %w", err)
		}

		// Ignore local dependency except if it's in the list of update then we throw an error
		if clientModule.Self().Kind == core.ModuleSourceKindLocal {
			if _, ok := updateReqs[filepath.Clean(clientGeneratorSource)]; ok {
				return nil, fmt.Errorf("cannot update local client %s", clientGeneratorSource)
			}

			newClientConfig[i] = client.Clone()

			continue
		}

		// If the client generator is a git module, we fetch the latest commit and
		// reconstruct the git ref with it or use the given version.
		repo := clientModule.Self().Git.CloneRef
		var updatedVersion string

		if version, ok := updateReqs[clientGeneratorSource]; ok && version != "" {
			updatedVersion = version
		} else {
			var latestCommit dagql.String
			err = dag.Select(ctx, dag.Root(), &latestCommit,
				dagql.Selector{
					Field: "git",
					Args: []dagql.NamedInput{
						{Name: "url", Value: dagql.String(repo)},
					},
				},
				dagql.Selector{
					Field: "head",
				},
				dagql.Selector{
					Field: "commit",
				},
			)
			if err != nil {
				return nil, fmt.Errorf("failed to get git module (%s) latest commit: %w", repo, err)
			}

			updatedVersion = latestCommit.String()
		}

		newClientConfig[i] = client.Clone()
		newClientConfig[i].Generator = fmt.Sprintf("%s@%s", clientModule.Self().Git.Symbolic, updatedVersion)

		// Remove the update request from the map
		delete(updateReqs, clientGeneratorSource)
	}

	// Verify that all updateReq has been processed, otherwise there's a
	// invalid update request.
	if len(updateReqs) > 0 {
		deps := slices.Collect(maps.Keys(updateReqs))

		return nil, fmt.Errorf("client(s) %q were requested to be updated, but were not found in the clients list", strings.Join(deps, ","))
	}

	src.ConfigClients = newClientConfig

	return src, nil
}

func (s *moduleSourceSchema) moduleSourceWithoutClient(
	ctx context.Context,
	src *core.ModuleSource,
	args struct {
		Path string
	},
) (*core.ModuleSource, error) {
	src = src.EditedClone()

	var configClients []*modules.ModuleConfigClient
	for _, client := range src.ConfigClients {
		if filepath.Clean(client.Directory) != filepath.Clean(args.Path) {
			configClients = append(configClients, client)
		}
	}

	if len(configClients) == len(src.ConfigClients) {
		return nil, fmt.Errorf("no client found at path %s", args.Path)
	}

	src.ConfigClients = configClients

	return src, nil
}

func rebasePatterns(patterns []string, base string) ([]string, error) {
	rebased := make([]string, 0, len(patterns))
	for _, pattern := range patterns {
		isNegation := strings.HasPrefix(pattern, "!")
		pattern = strings.TrimPrefix(pattern, "!")
		relPath := filepath.Join(base, pattern)
		if !filepath.IsLocal(relPath) {
			return nil, fmt.Errorf("include/exclude path %q escapes context", relPath)
		}
		if isNegation {
			relPath = "!" + relPath
		}
		rebased = append(rebased, relPath)
	}
	return rebased, nil
}

// Match a version string in a list of versions with optional subPath
// e.g. github.com/foo/daggerverse/mod@mod/v1.0.0
// e.g. github.com/foo/mod@v1.0.0
// TODO smarter matching logic, e.g. v1 == v1.0.0
func matchVersion(versions []string, match, subPath string) (string, error) {
	// If theres a subPath, first match on {subPath}/{match} for monorepo tags
	if subPath != "/" {
		rawSubPath, _ := strings.CutPrefix(subPath, "/")
		matched, err := matchVersion(versions, fmt.Sprintf("%s/%s", rawSubPath, match), "/")
		// no error means there's a match with subpath/match
		if err == nil {
			return matched, nil
		}
	}

	for _, v := range versions {
		if v == match {
			return v, nil
		}
	}
	return "", fmt.Errorf("unable to find version %s", match)
}
