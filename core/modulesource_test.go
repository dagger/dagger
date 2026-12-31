package core

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/dagger/dagger/core/gitref"
	"github.com/dagger/dagger/core/modules"

	"github.com/stretchr/testify/require"

	"github.com/dagger/dagger/dagql"
	"github.com/dagger/dagger/engine/engineutil"
)

type moduleSourceAttachTestSDK struct {
	dep dagql.AnyResult
}

type moduleSourceSelfCallsTestSDK struct {
	moduleSourceAttachTestSDK
}

func (sdk *moduleSourceSelfCallsTestSDK) AlwaysEnablesSelfCalls() bool {
	return true
}

func (sdk *moduleSourceAttachTestSDK) AsRuntime() (Runtime, bool) {
	return nil, false
}

func (sdk *moduleSourceAttachTestSDK) AsModuleTypes() (ModuleTypes, bool) {
	return nil, false
}

func (sdk *moduleSourceAttachTestSDK) AsCodeGenerator() (CodeGenerator, bool) {
	return nil, false
}

func (sdk *moduleSourceAttachTestSDK) AsClientGenerator() (ClientGenerator, bool) {
	return nil, false
}

func (sdk *moduleSourceAttachTestSDK) CloneForModuleSource(*ModuleSource) SDK {
	if sdk == nil {
		return nil
	}
	cp := *sdk
	return &cp
}

func (sdk *moduleSourceAttachTestSDK) AsModuleInitializer() (ModuleInitializer, bool) {
	return nil, false
}

func (sdk *moduleSourceAttachTestSDK) AsClientInitializer() (ClientInitializer, bool) {
	return nil, false
}

func (sdk *moduleSourceAttachTestSDK) AsModule() (dagql.ObjectResult[*Module], bool) {
	return dagql.ObjectResult[*Module]{}, false
}

func (sdk *moduleSourceAttachTestSDK) AsRuntimeTarget() (RuntimeTarget, bool) {
	return nil, false
}

func (sdk *moduleSourceAttachTestSDK) AttachDependencyResults(
	ctx context.Context,
	attach func(dagql.AnyResult) (dagql.AnyResult, error),
) ([]dagql.AnyResult, error) {
	_ = ctx
	attached, err := attach(sdk.dep)
	if err != nil {
		return nil, err
	}
	sdk.dep = attached
	return []dagql.AnyResult{attached}, nil
}

func TestModuleSourceAttachDependencyResultsRetainsSDKImpl(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	dep, err := dagql.NewResultForCall(
		dagql.String("sdk dependency"),
		moduleSourceTestSyntheticCall("moduleSourceSDKDep", dagql.String("")),
	)
	require.NoError(t, err)
	attachedDep, err := dagql.NewResultForCall(
		dagql.String("attached sdk dependency"),
		moduleSourceTestSyntheticCall("moduleSourceAttachedSDKDep", dagql.String("")),
	)
	require.NoError(t, err)

	sdk := &moduleSourceAttachTestSDK{dep: dep}
	src := &ModuleSource{SDKImpl: sdk}

	deps, err := src.AttachDependencyResults(ctx, nil, func(res dagql.AnyResult) (dagql.AnyResult, error) {
		require.Equal(t, dep.Unwrap(), res.Unwrap())
		return attachedDep, nil
	})
	require.NoError(t, err)
	require.Len(t, deps, 1)
	require.Equal(t, attachedDep.Unwrap(), deps[0].Unwrap())
	require.Equal(t, attachedDep.Unwrap(), sdk.dep.Unwrap())
}

func TestModuleSourcePersistenceRetainsSelfCallsCapability(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	src := &ModuleSource{
		SDK:     &SDKConfig{Source: "dang"},
		SDKImpl: &moduleSourceSelfCallsTestSDK{},
	}
	require.True(t, src.SelfCallsEnabled())

	encoded, err := src.EncodePersistedObject(ctx, dagql.NewPersistEncodeContext(nil, 0, nil))
	require.NoError(t, err)

	decoded, err := (&ModuleSource{}).DecodePersistedObject(ctx, dagql.NewPersistDecodeContext(nil, 0, nil), encoded.JSON)
	require.NoError(t, err)
	decodedSrc, ok := decoded.(*ModuleSource)
	require.True(t, ok)
	require.True(t, decodedSrc.SelfCallsEnabled())
}

func TestModuleSourceVersionProvenancePersistence(t *testing.T) {
	for _, explicit := range []*bool{nil, ptr(false), ptr(true)} {
		src := &ModuleSource{
			EngineVersion:                       "v1.0.0-beta.26",
			ConfigEngineVersion:                 "v0.19.0",
			EngineVersionOverride:               "v1.0.0-beta.26",
			DangVersion:                         "2.0",
			DangVersionDeclared:                 true,
			NativeManifest:                      true,
			ConfigDisableDefaultFunctionCaching: explicit,
			ManifestDependencies:                []*modules.ModuleConfigDependency{{Name: "go", Source: "github.com/acme/go@v1", Pin: "1234567890abcdef"}},
		}
		clone := src.Clone()
		clone.ManifestDependencies[0] = &modules.ModuleConfigDependency{Name: "other"}
		require.Equal(t, "go", src.ManifestDependencies[0].Name, "clone owns its manifest dependencies")
		if explicit != nil {
			*clone.ConfigDisableDefaultFunctionCaching = !*explicit
			require.Equal(t, *explicit, *src.ConfigDisableDefaultFunctionCaching, "clone owns its optional config setting")
		}
		encoded, err := src.EncodePersistedObject(t.Context(), dagql.NewPersistEncodeContext(nil, 0, nil))
		require.NoError(t, err)
		decoded, err := (&ModuleSource{}).DecodePersistedObject(t.Context(), dagql.NewPersistDecodeContext(nil, 0, nil), encoded.JSON)
		require.NoError(t, err)
		got := decoded.(*ModuleSource)
		require.Equal(t, src.EngineVersion, got.EngineVersion)
		require.Equal(t, src.ConfigEngineVersion, got.ConfigEngineVersion)
		require.Equal(t, src.EngineVersionOverride, got.EngineVersionOverride)
		require.Equal(t, explicit, got.ConfigDisableDefaultFunctionCaching)
		require.Equal(t, src.DangVersion, got.DangVersion)
		require.True(t, got.DangVersionDeclared)
		require.Equal(t, src.ManifestDependencies, got.ManifestDependencies)
		require.True(t, got.NativeManifest)
	}
}

func TestGitModuleSourceSymbolic(t *testing.T) {
	testCases := []struct {
		name         string
		cloneRef     string
		rootSubpath  string
		versionQuery string
		version      string
		selector     gitref.SelectorType
		expected     string
	}{
		{
			name:        "Go-style URL",
			cloneRef:    "https://github.com/user/repo.git",
			rootSubpath: "subdir",
			expected:    "https://github.com/user/repo.git/subdir",
		},
		{
			name:        "SCP-like reference",
			cloneRef:    "git@github.com:user/repo.git",
			rootSubpath: "subdir",
			expected:    "git@github.com:user/repo.git/subdir",
		},
		{
			name:        "SCP-like reference with no subdir",
			cloneRef:    "git@github.com:user/repo.git",
			rootSubpath: "",
			expected:    "git@github.com:user/repo.git",
		},
		{
			name:         "version query",
			cloneRef:     "https://github.com/user/repo.git",
			rootSubpath:  "subdir",
			versionQuery: "v1.2",
			expected:     "https://github.com/user/repo.git/subdir@v1.2",
		},
		{
			name:        "literal Git ref",
			cloneRef:    "https://github.com/user/repo.git",
			rootSubpath: "subdir",
			version:     "v1.2",
			selector:    gitref.GitRefSelector,
			expected:    "https://github.com/user/repo.git#v1.2:subdir",
		},
		{
			name:     "literal Git ref at repository root",
			cloneRef: "https://github.com/user/repo.git",
			version:  "v1.2",
			selector: gitref.GitRefSelector,
			expected: "https://github.com/user/repo.git#v1.2",
		},
		{
			name:        "literal Git ref with explicit dot subpath",
			cloneRef:    "https://github.com/user/repo.git",
			rootSubpath: ".",
			version:     "v1.2",
			selector:    gitref.GitRefSelector,
			expected:    "https://github.com/user/repo.git#v1.2",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			src := &ModuleSource{
				Kind: ModuleSourceKindGit,
				Git: &GitModuleSource{
					CloneRef:     tc.cloneRef,
					VersionQuery: tc.versionQuery,
					Version:      tc.version,
					Selector:     tc.selector,
				},
				SourceRootSubpath: tc.rootSubpath,
			}
			result := src.AsString()
			require.Equal(t, tc.expected, result, "AsString() returned unexpected result")
		})
	}
}

func TestWorkspaceContextDirPath(t *testing.T) {
	t.Parallel()

	// Workspace.directory resolves relative paths against the workspace cwd but
	// absolute paths against the workspace root. A module's contextual
	// (+defaultPath) path is always root-relative, so the helper must always
	// return an absolute, root-anchored path (relative defaultPath joined onto
	// the module root subpath first).
	testCases := []struct {
		name              string
		sourceRootSubpath string
		defaultPath       string
		expected          string
	}{
		{
			name:              "relative path joins module root subpath and anchors to root",
			sourceRootSubpath: "mod",
			defaultPath:       "sub",
			expected:          "/mod/sub",
		},
		{
			name:              "relative dot resolves to the module root subpath",
			sourceRootSubpath: "mod",
			defaultPath:       ".",
			expected:          "/mod",
		},
		{
			name:              "absolute path ignores the module root subpath",
			sourceRootSubpath: "mod",
			defaultPath:       "/etc",
			expected:          "/etc",
		},
		{
			name:              "empty subpath with dot resolves to the workspace root",
			sourceRootSubpath: "",
			defaultPath:       ".",
			expected:          "/",
		},
		{
			name:              "empty subpath with relative path anchors to root",
			sourceRootSubpath: "",
			defaultPath:       "foo",
			expected:          "/foo",
		},
		{
			name:              "parent traversal stays within the workspace tree",
			sourceRootSubpath: "a/b",
			defaultPath:       "..",
			expected:          "/a",
		},
		{
			name:              "sibling traversal stays within the workspace root",
			sourceRootSubpath: "mod",
			defaultPath:       "../sibling",
			expected:          "/sibling",
		},
		{
			// Root-anchoring clamps any traversal above the workspace root, so
			// the resulting path is always "..-free" and never trips
			// Workspace.directory's escape-the-root rejection.
			name:              "over-escaping traversal clamps to the workspace root",
			sourceRootSubpath: "mod",
			defaultPath:       "../../..",
			expected:          "/",
		},
		{
			name:              "unclean relative path is normalized",
			sourceRootSubpath: "mod",
			defaultPath:       "./sub/./x",
			expected:          "/mod/sub/x",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, workspaceContextDirPath(tc.sourceRootSubpath, tc.defaultPath))
		})
	}
}

func TestModuleSourceContextIsWorkspace(t *testing.T) {
	t.Parallel()

	localWorkspace := &Workspace{}
	localWorkspace.SetSource(NewWorkspaceSourceClientLocal("/repo"))
	overlaidWorkspace := &Workspace{}
	overlaidWorkspace.SetSource(NewWorkspaceSourceOverlay(NewWorkspaceSourceClientLocal("/repo"), nil, nil, dagql.ObjectResult[*Changeset]{}))
	valueWorkspace := &Workspace{}
	valueWorkspace.SetSource(NewWorkspaceSourceDirectory(dagql.ObjectResult[*Directory]{}))

	local := func(contextDir, subpath string) *ModuleSource {
		return &ModuleSource{
			Kind:              ModuleSourceKindLocal,
			SourceRootSubpath: subpath,
			Local:             &LocalModuleSource{ContextDirectoryPath: contextDir},
		}
	}
	backing, err := dagql.NewResultForCall(&Workspace{}, moduleSourceTestSyntheticCall("workspaceBacking", &Workspace{}))
	require.NoError(t, err)
	workspaceBacked := &ModuleSource{
		Kind:              ModuleSourceKindGit,
		SourceRootSubpath: "mod",
		Git:               &GitModuleSource{},
		Workspace:         dagql.ObjectResult[*Workspace]{Result: backing},
	}

	testCases := []struct {
		name     string
		src      *ModuleSource
		ws       *Workspace
		expected bool
	}{
		{"local module under the workspace root", local("/repo", "mods/a"), localWorkspace, true},
		{"local module at the workspace root", local("/repo", "."), localWorkspace, true},
		{"unclean context path", local("/repo/", "mods/a"), localWorkspace, true},
		{"overlaid workspace keeps its host root", local("/repo", "mods/a"), overlaidWorkspace, true},
		{"local module in another repository", local("/other", "reader"), localWorkspace, false},
		{"local module in a nested repository", local("/repo/vendor/tool", "."), localWorkspace, false},
		{"local module outside a value workspace", local("/repo", "mods/a"), valueWorkspace, false},
		{"git module", &ModuleSource{Kind: ModuleSourceKindGit, SourceRootSubpath: "reader", Git: &GitModuleSource{}}, localWorkspace, false},
		{"git module in a value workspace", &ModuleSource{Kind: ModuleSourceKindGit, Git: &GitModuleSource{}}, valueWorkspace, false},
		{"workspace-backed module", workspaceBacked, localWorkspace, true},
		{"directory module", &ModuleSource{Kind: ModuleSourceKindDir, SourceRootSubpath: "mod"}, valueWorkspace, true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.expected, tc.src.contextIsWorkspace(tc.ws))
		})
	}
}

func moduleSourceTestSyntheticCall(op string, typ dagql.Typed) *dagql.ResultCall {
	return &dagql.ResultCall{
		Kind:        dagql.ResultCallKindSynthetic,
		SyntheticOp: op,
		Type:        dagql.NewResultCallType(typ.Type()),
	}
}

func TestLocalContextFilePath(t *testing.T) {
	ctxPath := t.TempDir()
	src := &ModuleSource{
		Kind:              ModuleSourceKindLocal,
		Local:             &LocalModuleSource{ContextDirectoryPath: ctxPath},
		SourceRootSubpath: "module",
	}
	for _, tc := range []struct {
		path string
		want string
	}{
		{"dagger-module.toml", filepath.Join(ctxPath, "module", "dagger-module.toml")},
		{"../shared/config", filepath.Join(ctxPath, "shared", "config")},
		{"/shared/config", filepath.Join(ctxPath, "shared", "config")},
	} {
		t.Run(tc.path, func(t *testing.T) {
			path, err := src.localContextFilePath(tc.path)
			require.NoError(t, err)
			require.Equal(t, tc.want, path)
		})
	}
	// The direct read must reject escapes before contacting the caller's host.
	fs := NewModuleSourceFS(&engineutil.Client{}, src)
	for _, path := range []string{"../../outside", "/../outside"} {
		t.Run(path, func(t *testing.T) {
			_, err := fs.ReadFile(t.Context(), path)
			require.ErrorContains(t, err, "outside of context directory")
		})
	}
	src.Local.Foreign = true
	_, err := fs.ReadFile(t.Context(), "dagger-module.toml")
	require.ErrorIs(t, err, ErrForeignModuleContext)
}

func TestModuleSourceOriginSymbolic(t *testing.T) {
	t.Parallel()

	root := func(s string) *string { return &s }
	for _, tc := range []struct {
		root    *string
		subpath string
		want    string
	}{
		{root("github.com/org/repo"), ".dagger/modules/go", "github.com/org/repo/.dagger/modules/go"},
		{root("github.com/org/repo"), ".", "github.com/org/repo"},
		{root(""), ".dagger/modules/go", ".dagger/modules/go"},
		{root(""), ".", "."},
		{nil, ".dagger/modules/go", ""},
	} {
		src := &ModuleSource{Kind: ModuleSourceKindDir, SourceRootSubpath: tc.subpath, DirSrc: &DirModuleSource{OriginRoot: tc.root}}
		require.Equal(t, tc.want, src.OriginSymbolic(), tc)
	}
	require.Empty(t, (&ModuleSource{Kind: ModuleSourceKindGit, Git: &GitModuleSource{Symbolic: "github.com/org/repo"}}).OriginSymbolic())
}

func TestDirDependencySourceArgs(t *testing.T) {
	t.Parallel()

	dir := func(subpath string, root *string) *ModuleSource {
		return &ModuleSource{Kind: ModuleSourceKindDir, SourceRootSubpath: subpath, DirSrc: &DirModuleSource{OriginRoot: root}}
	}
	args := func(t *testing.T, parent *ModuleSource, depSrcRef string) []dagql.NamedInput {
		t.Helper()
		args, err := dirDependencySourceArgs(parent, depSrcRef)
		require.NoError(t, err)
		return args
	}
	// dep is the source asModuleSource builds from the selected arguments.
	dep := func(t *testing.T, args []dagql.NamedInput) *ModuleSource {
		t.Helper()
		src := &ModuleSource{Kind: ModuleSourceKindDir, DirSrc: &DirModuleSource{}}
		for _, arg := range args {
			switch arg.Name {
			case "sourceRootPath":
				src.SourceRootSubpath = string(arg.Value.(dagql.String))
			case "originRoot":
				root := arg.Value.(dagql.Optional[dagql.String]).Value.String()
				src.DirSrc.OriginRoot = &root
			case "originHostPath":
				src.DirSrc.OriginHostPath = string(arg.Value.(dagql.String))
			case "originAddress":
				src.DirSrc.OriginAddress = string(arg.Value.(dagql.String))
			}
		}
		return src
	}
	gitRoot, localRoot := "github.com/dagger/dagger", ""

	goDep := dep(t, args(t, dir(".dagger/modules/engine-dev", &gitRoot), "../go"))
	require.Equal(t, "github.com/dagger/dagger/.dagger/modules/go", goDep.OriginSymbolic())

	require.Equal(t, ".dagger/modules/go",
		dep(t, args(t, dir(".dagger/modules/engine-dev", &localRoot), "../go")).OriginSymbolic())

	// A dependency of a dependency keeps the origin too.
	codegen := dep(t, args(t, dir(".dagger/modules/engine-dev", &gitRoot), "../../../cmd/codegen"))
	require.Equal(t, "github.com/dagger/dagger/cmd/codegen", codegen.OriginSymbolic())
	require.Equal(t, "github.com/dagger/dagger/.dagger/modules/go",
		dep(t, args(t, codegen, "../../.dagger/modules/go")).OriginSymbolic())

	// Without an origin the selection is the one it always was.
	require.Equal(t, []dagql.NamedInput{
		{Name: "sourceRootPath", Value: dagql.String(".dagger/modules/go")},
		{Name: "disableFindUp", Value: dagql.Boolean(true)},
	}, args(t, dir(".dagger/modules/engine-dev", nil), "../go"))

	// A path that leaves the tree is no module of the tree.
	require.Empty(t, dep(t, args(t, dir("modules/app", &gitRoot), "../../../outside")).OriginSymbolic())

	// In a tree read from the host, a dependency keeps the tree's host path.
	hostDir := dir(".dagger/modules/engine-dev", &localRoot)
	hostDir.DirSrc.OriginHostPath = "/home/user/dagger"
	require.Equal(t, "/home/user/dagger", dep(t, args(t, hostDir, "../go")).DirSrc.OriginHostPath)
	require.Empty(t, dep(t, args(t, hostDir, "../../../../outside")).DirSrc.OriginHostPath)

	// In a git module's tree, it keeps the tree's address.
	gitDir := dir(".dagger/modules/engine-dev", &gitRoot)
	gitDir.DirSrc.OriginAddress = "github.com/dagger/dagger@0123456789abcdef0123456789abcdef01234567"
	require.Equal(t, gitDir.DirSrc.OriginAddress, dep(t, args(t, gitDir, "../go")).DirSrc.OriginAddress)
	require.Empty(t, dep(t, args(t, gitDir, "../../../../outside")).DirSrc.OriginAddress)
}
